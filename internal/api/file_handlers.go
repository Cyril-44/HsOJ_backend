package api

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

type downloadRecordKey struct{}

func fileParam(r *http.Request) string {
	if id := chi.URLParam(r, "id"); id != "" {
		return id
	}
	return chi.URLParam(r, "fileId")
}

// Every URL and byte request goes through this gate. No MinIO capability URL
// or inline preview is exposed, so downloading never bypasses authentication.
func (s *Server) authorizeFileDownload(next http.Handler) http.Handler {
	protected := s.requireRecaptcha("file_download", true)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := s.auth.ContextUser(r.Context())
		if !ok {
			httpx.Fail(w, r, 401, "unauthorized", "login required", nil)
			return
		}
		id, err := uuid.Parse(fileParam(r))
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "invalid file id", nil)
			return
		}
		// Problem managers (owner, manage grants, platform admins) download
		// their problem's testdata by default; ordinary readers are denied on
		// the generic route (testdata bytes are served through problem-scoped
		// preview endpoints that enforce problem visibility).
		record, err := s.storageService.Record(id.String())
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		if record.Category != storage.TestData || !s.problemService.CanManage(actor.ID, record.ProblemSlug) {
			record, err = s.storageService.AuthorizeDownload(actor.ID, id.String())
			if err != nil {
				s.writeStorageError(w, r, err)
				return
			}
		}
		// The personal-drive alias must not provide a second path to other categories.
		if chi.URLParam(r, "fileId") != "" && record.Category != storage.UserData {
			s.writeStorageError(w, r, storage.ErrForbidden)
			return
		}
		if record.Category == storage.TestData {
			if _, err := s.problemService.Problem(actor.ID, record.ProblemSlug); err != nil {
				s.writeStorageError(w, r, storage.ErrForbidden)
				return
			}
		}
		w.Header().Set("Cache-Control", "private, no-store")
		r = r.WithContext(context.WithValue(r.Context(), downloadRecordKey{}, record))
		if record.Category == storage.Assets {
			next.ServeHTTP(w, r)
		} else {
			protected.ServeHTTP(w, r)
		}
	})
}

func (s *Server) downloadURL(w http.ResponseWriter, r *http.Request) {
	record := r.Context().Value(downloadRecordKey{}).(storage.FileRecord)
	httpx.Write(w, r, http.StatusOK, map[string]any{"fileId": record.ID, "category": record.Category, "url": "/files/" + record.ID + "/raw", "expiresIn": 0})
}

func (s *Server) fileRaw(w http.ResponseWriter, r *http.Request) {
	record := r.Context().Value(downloadRecordKey{}).(storage.FileRecord)
	content, err := s.storageService.Get(r.Context(), record.ID)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	w.Header().Set("X-Request-ID", httpx.RequestID(r))
	w.Header().Set("Content-Type", record.ContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	disposition := "attachment"
	if record.Category == storage.Assets {
		switch strings.ToLower(strings.TrimSpace(strings.Split(record.ContentType, ";")[0])) {
		case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif":
			disposition = "inline"
		}
	}
	w.Header().Set("Content-Disposition", disposition+`; filename="`+record.ID+`"`)
	_, _ = w.Write([]byte(content))
}

func (s *Server) uploadFile(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Category      storage.Category `json:"category"`
		ProblemSlug   string           `json:"problemSlug"`
		ContentType   string           `json:"contentType"`
		Content       *string          `json:"content"`
		ContentBase64 *string          `json:"contentBase64"`
	}
	// JSON 上传只服务 assets（题图/附件）；题目文件与测试数据走各自的
	// 专用端点（/problems/{slug}/files 与 multipart /files/upload）。
	if decode(r, &input) != nil || (input.Content == nil) == (input.ContentBase64 == nil) || input.Category != storage.Assets {
		httpx.Fail(w, r, 400, "invalid_input", "category must be assets; provide exactly one of content/contentBase64", nil)
		return
	}
	content, err := fileContent(input.Content, input.ContentBase64)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	record, err := s.storageService.Put(r.Context(), storage.Assets, actor.ID, "", content, input.ContentType)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, record)
}

// problemFileSpace resolves the slug's file-space permission guard: the
// caller must manage the problem (mirrors managedTestdata's check).
func (s *Server) problemFileSpace(w http.ResponseWriter, r *http.Request) (string, bool) {
	actor, _ := s.auth.ContextUser(r.Context())
	slug := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slug")))
	if slug == "" || !s.problemService.CanManage(actor.ID, slug) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return "", false
	}
	return slug, true
}

// problemFileList serves one problem's uploaded originals.
func (s *Server) problemFileList(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": s.storageService.ProblemFiles(slug)})
}

// problemFileUpload accepts multipart/form-data into the problem file space;
// streaming like /files/upload but relative paths are preserved (folder
// upload), optionally rooted under the `path` form field (target directory).
func (s *Server) problemFileUpload(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	reader, err := r.MultipartReader()
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "expected multipart/form-data with a file part", nil)
		return
	}
	uploaded := make([]storage.FileRecord, 0, 1)
	prefix := ""
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "malformed multipart body: "+err.Error(), nil)
			return
		}
		if part.FormName() == "path" {
			value, _ := io.ReadAll(io.LimitReader(part, 4096))
			trimmed := strings.TrimSpace(string(value))
			if trimmed != "" {
				clean, err := SanitizeRelPath(trimmed)
				if err != nil {
					httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", err.Error(), map[string]any{"field": "path", "reason": "format"})
					return
				}
				prefix = clean + "/"
			}
			continue
		}
		if part.FormName() != "file" {
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 1<<20))
			continue
		}
		name, err := SanitizeRelPath(prefix + part.FileName())
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "file part requires a valid path: "+err.Error(), nil)
			return
		}
		contentType := strings.TrimSpace(strings.Split(part.Header.Get("Content-Type"), ";")[0])
		content, err := io.ReadAll(io.LimitReader(part, importMaxBytes+1))
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "file part could not be read: "+err.Error(), nil)
			return
		}
		if int64(len(content)) > importMaxBytes {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "file exceeds the 200 MiB limit", map[string]any{"limit": importMaxBytes, "size": int64(len(content))})
			return
		}
		if contentType == "" || strings.HasPrefix(strings.ToLower(contentType), "application/octet-stream") {
			if guessed := mime.TypeByExtension(strings.ToLower(path.Ext(name))); guessed != "" {
				contentType = strings.Split(guessed, ";")[0]
			}
		}
		if contentType == "" && len(content) > 0 {
			sniff := len(content)
			if sniff > 512 {
				sniff = 512
			}
			contentType = strings.Split(http.DetectContentType(content[:sniff]), ";")[0]
		}
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		record, err := s.storageService.PutNamed(r.Context(), storage.ProblemFile, actor.ID, slug, name, string(content), contentType)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		uploaded = append(uploaded, *record)
	}
	if len(uploaded) == 0 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "a file part is required", nil)
		return
	}
	for _, record := range uploaded {
		s.cleanupReplacedPath(actor.ID, slug, record)
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"items": uploaded})
}

// problemFileImport pulls a URL server-side into the problem file space
// (题目文件树的「输入链接」上传)：存为 uploadDir 指定目录下的文件，
// 名称取 body.name 或 URL basename，路径经 SanitizeRelPath。
func (s *Server) problemFileImport(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	var input struct {
		URL  string `json:"url"`
		Name string `json:"name"`
		Dir  string `json:"dir"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.URL) == "" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "url is required", nil)
		return
	}
	fetched, err := s.fetchImport(r.Context(), input.URL, input.Name)
	if err != nil {
		var imp *importError
		if errors.As(err, &imp) {
			httpx.Fail(w, r, imp.status, imp.code, imp.message, imp.details)
			return
		}
		s.writeStorageError(w, r, err)
		return
	}
	dir := ""
	if strings.TrimSpace(input.Dir) != "" {
		clean, err := SanitizeRelPath(input.Dir)
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", err.Error(), map[string]any{"field": "dir", "reason": "format"})
			return
		}
		dir = clean
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = path.Base(strings.TrimSpace(input.URL))
	}
	full, err := SanitizeRelPath(strings.TrimSuffix(dir, "/") + "/" + name)
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "file name must be a valid path: "+err.Error(), nil)
		return
	}
	contentType := fetched.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	record, err := s.storageService.PutNamed(r.Context(), storage.ProblemFile, actor.ID, slug, full, fetched.Content, contentType)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	s.cleanupReplacedPath(actor.ID, slug, *record)
	httpx.Write(w, r, http.StatusCreated, map[string]any{"items": []storage.FileRecord{*record}})
}

// cleanupReplacedPath implements cloud-drive replace semantics: after a
// file lands on an occupied path, older records at the same path are hard
// deleted — unless a testdata draft/published revision still references
// them, in which case they stay (immutable history) and the caller's list
// keeps both (the panel surfaces the newest).
func (s *Server) cleanupReplacedPath(actorID uuid.UUID, slug string, keep storage.FileRecord) {
	items := s.storageService.ProblemFiles(slug)
	for _, item := range items {
		if item.ID == keep.ID || item.Name != keep.Name {
			continue
		}
		id, err := uuid.Parse(item.ID)
		if err != nil {
			continue
		}
		if refs, err := s.problemService.FileReferences(actorID, slug, id); err != nil || len(refs) > 0 {
			continue
		}
		_ = s.storageService.DeleteProblemFile(context.Background(), slug, item.ID)
	}
}

// problemFileMove renames / relocates one problem file (PATCH {path}).
func (s *Server) problemFileMove(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	var input struct {
		Path string `json:"path"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", `body must be {"path": ...}`, nil)
		return
	}
	target, err := SanitizeRelPath(input.Path)
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", err.Error(), map[string]any{"field": "path", "reason": "format"})
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	record, err := s.storageService.MoveProblemFile(slug, fileParam(r), target)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	s.cleanupReplacedPath(actor.ID, slug, record)
	httpx.Write(w, r, http.StatusOK, record)
}

// problemFileDelete removes one file from the problem space.
func (s *Server) problemFileDelete(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	fileID, err := uuid.Parse(fileParam(r))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid file id", nil)
		return
	}
	refs, err := s.problemService.FileReferences(actor.ID, slug, fileID)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	if len(refs) > 0 {
		httpx.Fail(w, r, http.StatusConflict, "file_in_use", "file is referenced by testdata", map[string]any{"references": refs})
		return
	}
	if err := s.storageService.DeleteProblemFile(r.Context(), slug, fileParam(r)); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true})
}

// uploadFileMultipart handles POST /files/upload (multipart/form-data):
// fields category, problemSlug, name + the "file" part. Streams straight
// from the browser — no JSON base64 and no 2 MiB cap; the bound matches the
// import path (200 MiB). Categories, permission checks, CAPTCHA rules and
// the registry record are identical to POST /files. Not registered under
// the idempotency middleware (bodies exceed its cache cap); retries are
// user-driven.
func (s *Server) uploadFileMultipart(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	reader, err := r.MultipartReader()
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "expected multipart/form-data with a file part", nil)
		return
	}
	var (
		category    storage.Category
		problemSlug string
		nameHint    string
		contentType string
		content     []byte
		fileSeen    bool
	)
	for {
		// NextRawPart: NextPart synthesizes a default part Content-Type
		// (application/octet-stream whenever a filename is present), which
		// would defeat the filename-extension and magic-byte sniffing below.
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "malformed multipart body: "+err.Error(), nil)
			return
		}
		field := part.FormName()
		if field != "file" {
			value, _ := io.ReadAll(io.LimitReader(part, 4096))
			switch field {
			case "category":
				category = storage.Category(strings.TrimSpace(string(value)))
			case "problemSlug":
				problemSlug = strings.TrimSpace(string(value))
			case "name":
				nameHint = importSanitizeName(string(value))
			case "contentType":
				contentType = strings.TrimSpace(string(value))
			}
			continue
		}
		fileSeen = true
		if hint := part.FileName(); hint != "" && nameHint == "" {
			nameHint = importSanitizeName(hint)
		}
		// Browsers and Go's CreateFormFile label unknown files
		// application/octet-stream; that generic value must not mask the
		// filename-extension / magic-byte sniffing below.
		if declared := part.Header.Get("Content-Type"); declared != "" && !strings.HasPrefix(strings.ToLower(declared), "application/octet-stream") && contentType == "" {
			contentType = strings.TrimSpace(strings.Split(declared, ";")[0])
		}
		content, err = io.ReadAll(io.LimitReader(part, importMaxBytes+1))
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "file part could not be read: "+err.Error(), nil)
			return
		}
	}
	if !fileSeen || (category != storage.TestData && category != storage.Assets) {
		httpx.Fail(w, r, 400, "invalid_input", "category must be testdata or assets; a file part is required", nil)
		return
	}
	if int64(len(content)) > importMaxBytes {
		httpx.Fail(w, r, 413, "request_too_large", "uploaded file exceeds the 200 MiB limit", map[string]any{"limit": importMaxBytes, "size": int64(len(content))})
		return
	}
	if category == storage.TestData && (problemSlug == "" || !s.problemService.CanManage(actor.ID, problemSlug)) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	if contentType == "" {
		if guessed := mime.TypeByExtension(strings.ToLower(path.Ext(nameHint))); guessed != "" {
			contentType = strings.Split(guessed, ";")[0]
		}
	}
	if contentType == "" && len(content) > 0 {
		sniffLen := len(content)
		if sniffLen > 512 {
			sniffLen = 512
		}
		contentType = strings.Split(http.DetectContentType(content[:sniffLen]), ";")[0]
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	save := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record, err := s.storageService.Put(r.Context(), category, actor.ID, problemSlug, string(content), contentType)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		httpx.Write(w, r, http.StatusCreated, record)
	})
	if category == storage.Assets {
		save.ServeHTTP(w, r)
	} else {
		s.requireRecaptcha("file_write", true)(save).ServeHTTP(w, r)
	}
}

func (s *Server) managedTestdata(w http.ResponseWriter, r *http.Request) (storage.FileRecord, bool) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(fileParam(r))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid file id", nil)
		return storage.FileRecord{}, false
	}
	record, err := s.storageService.Record(id.String())
	if err != nil {
		s.writeStorageError(w, r, err)
		return storage.FileRecord{}, false
	}
	if record.Category != storage.TestData || !s.problemService.CanManage(actor.ID, record.ProblemSlug) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return storage.FileRecord{}, false
	}
	return record, true
}

func fileContent(text, encoded *string) (string, error) {
	if (text == nil) == (encoded == nil) {
		return "", storage.ErrInvalid
	}
	if text != nil {
		return *text, nil
	}
	raw, err := base64.StdEncoding.DecodeString(*encoded)
	if err != nil {
		return "", storage.ErrInvalid
	}
	return string(raw), nil
}
