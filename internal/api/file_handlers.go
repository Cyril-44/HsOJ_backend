package api

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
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
func (s *Server) authorizeFileAccess(next http.Handler) http.Handler {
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
		record, err := s.downloadableFile(actor.ID, id.String())
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), downloadRecordKey{}, record)))
	})
}

func (s *Server) downloadURL(w http.ResponseWriter, r *http.Request) {
	record := r.Context().Value(downloadRecordKey{}).(storage.FileRecord)
	httpx.Write(w, r, http.StatusOK, map[string]any{"fileId": record.ID, "category": record.Category, "url": "/personal/files/" + record.ID + "/raw", "expiresIn": 0})
}

func (s *Server) fileRaw(w http.ResponseWriter, r *http.Request) {
	record := r.Context().Value(downloadRecordKey{}).(storage.FileRecord)
	s.streamRawRecord(w, r, record)
}

// streamRawRecord serves authorized objects without buffering them in the API
// process. It accepts one byte range and rejects malformed or unsatisfiable
// ranges before opening the object.
func (s *Server) streamRawRecord(w http.ResponseWriter, r *http.Request, record storage.FileRecord) {
	size := record.Size
	start, end := int64(-1), int64(-1)
	status := http.StatusOK
	rangeHeader := strings.TrimSpace(r.Header.Get("Range"))
	if ifRange := strings.TrimSpace(r.Header.Get("If-Range")); ifRange != "" && ifRange != `"`+record.Checksum+`"` {
		rangeHeader = ""
	}
	if rangeHeader != "" {
		var ok bool
		start, end, ok = parseSingleByteRange(rangeHeader, size)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			http.Error(w, "requested range is not satisfiable", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		status = http.StatusPartialContent
	}
	length := size
	if status == http.StatusPartialContent {
		length = end - start + 1
	}
	object, err := s.storageService.OpenRecord(r.Context(), record, start, end)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	defer object.Close()
	reader := bufio.NewReader(object)
	if length == 0 {
		if _, readErr := reader.ReadByte(); readErr != io.EOF {
			if readErr == nil {
				err = storage.ErrInvalid
			} else {
				err = readErr
			}
			s.writeStorageError(w, r, err)
			return
		}
	} else if _, err := reader.Peek(1); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	w.Header().Set("X-Request-ID", httpx.RequestID(r))
	contentType := record.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	disposition := "attachment"
	if record.Category == storage.Assets {
		switch strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0])) {
		case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif":
			disposition = "inline"
		}
	}
	w.Header().Set("Content-Disposition", disposition+`; filename="`+record.ID+`"`)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", `"`+record.Checksum+`"`)
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	}
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(status)
	_, _ = io.CopyN(w, reader, length)
}

func parseSingleByteRange(value string, size int64) (int64, int64, bool) {
	if size <= 0 || !strings.HasPrefix(value, "bytes=") || strings.Contains(value, ",") {
		return 0, 0, false
	}
	parts := strings.SplitN(strings.TrimPrefix(value, "bytes="), "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	if parts[0] == "" {
		suffix, ok := parseRangeDecimal(parts[1])
		if !ok || suffix <= 0 {
			return 0, 0, false
		}
		if suffix > size {
			suffix = size
		}
		return size - suffix, size - 1, true
	}
	start, ok := parseRangeDecimal(parts[0])
	if !ok || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if parts[1] != "" {
		end, ok = parseRangeDecimal(parts[1])
		if !ok || end < start {
			return 0, 0, false
		}
		if end >= size {
			end = size - 1
		}
	}
	return start, end, true
}

func parseRangeDecimal(value string) (int64, bool) {
	if value == "" {
		return 0, false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return 0, false
		}
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	return parsed, err == nil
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
// caller must have problem edit permission, including delegated editors.
func (s *Server) problemFileSpace(w http.ResponseWriter, r *http.Request) (string, bool) {
	actor, _ := s.auth.ContextUser(r.Context())
	slug := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slug")))
	if slug == "" || !s.problemService.Can(actor.ID, slug, problem.PermissionEdit) {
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
	actor, _ := s.auth.ContextUser(r.Context())
	snapshot, err := s.problemService.Editor(actor.ID, slug)
	if err != nil {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	files, err := s.storageService.ProblemFilesForProblem(r.Context(), snapshot.ID, slug)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": files})
}

const (
	maxUploadFiles    = 500
	maxMultipartBytes = importMaxBytes + 4<<20
)

// Validate and stage the whole multipart batch before publishing any records.
// Each request uses one V3 check, regardless of its number of files.
func (s *Server) problemFileUpload(w http.ResponseWriter, r *http.Request) {
	releaseIngress, ok := s.acquireUploadIngress(w, r)
	if !ok {
		return
	}
	defer releaseIngress()
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, maxMultipartBytes)
	var progressBody *receivingBody
	if progress {
		progressBody = s.trackUploadReceiving(r, actor.ID, uploadID)
	}
	reader, err := r.MultipartReader()
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "expected multipart/form-data", nil)
		return
	}
	directory, err := os.MkdirTemp("", "hsoj-upload-*")
	if err != nil {
		httpx.Fail(w, r, 503, "storage_error", "cannot stage upload", nil)
		return
	}
	defer os.RemoveAll(directory)
	type stagedFile struct{ name, contentType, temporary string }
	staged := make([]stagedFile, 0)
	names := make(map[string]bool)
	prefix := ""
	operationID := uuid.New()
	var total int64
	readFailure := func(err error) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpx.Fail(w, r, 413, "request_too_large", "multipart request exceeds the limit", nil)
		} else {
			httpx.Fail(w, r, 400, "invalid_input", "incomplete or malformed multipart upload", nil)
		}
	}
	for parts := 0; ; parts++ {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			if progressBody != nil {
				progressBody.finish()
			}
			break
		}
		if err != nil {
			readFailure(err)
			return
		}
		if parts >= maxUploadFiles*2+2 {
			httpx.Fail(w, r, 413, "request_too_large", "too many multipart fields", nil)
			return
		}
		if part.FormName() == "operationId" {
			value, err := io.ReadAll(io.LimitReader(part, 37))
			if err != nil {
				readFailure(err)
				return
			}
			parsed, err := uuid.Parse(string(value))
			if err != nil || parsed == uuid.Nil {
				s.writeStorageError(w, r, storage.ErrInvalid)
				return
			}
			operationID = parsed
			continue
		}
		if part.FormName() == "path" {
			value, err := io.ReadAll(io.LimitReader(part, 4097))
			if err != nil {
				readFailure(err)
				return
			}
			if len(value) > 4096 {
				httpx.Fail(w, r, 400, "invalid_input", "path field exceeds 4096 bytes", nil)
				return
			}
			prefix = ""
			if trimmed := strings.TrimSpace(string(value)); trimmed != "" {
				clean, err := SanitizeRelPath(trimmed)
				if err != nil {
					httpx.Fail(w, r, 400, "invalid_input", err.Error(), map[string]any{"field": "path"})
					return
				}
				prefix = clean + "/"
			}
			continue
		}
		if part.FormName() != "file" || len(staged) >= maxUploadFiles {
			httpx.Fail(w, r, 400, "invalid_input", "expected 1 to 500 file parts and optional path fields", nil)
			return
		}
		name, err := SanitizeRelPath(prefix + part.FileName())
		if err != nil || part.FileName() == "" || names[name] {
			httpx.Fail(w, r, 400, "invalid_input", "file paths must be valid and unique within a batch", nil)
			return
		}
		names[name] = true
		file, err := os.CreateTemp(directory, "part-*")
		if err != nil {
			httpx.Fail(w, r, 503, "storage_error", "cannot stage upload", nil)
			return
		}
		size, readErr := io.Copy(file, io.LimitReader(part, importMaxBytes-total+1))
		closeErr := file.Close()
		if readErr != nil {
			readFailure(readErr)
			return
		}
		if closeErr != nil {
			httpx.Fail(w, r, 503, "storage_error", "cannot finish staging upload", nil)
			return
		}
		total += size
		if total > importMaxBytes {
			httpx.Fail(w, r, 413, "request_too_large", "batch file content exceeds 200 MiB", map[string]any{"limit": importMaxBytes})
			return
		}
		contentType := strings.TrimSpace(strings.Split(part.Header.Get("Content-Type"), ";")[0])
		staged = append(staged, stagedFile{name, contentType, file.Name()})
	}
	if len(staged) == 0 {
		httpx.Fail(w, r, 400, "invalid_input", "a file part is required", nil)
		return
	}
	release, queueErr := s.acquireUploadDestination(w, r, actor.ID, uploadID, "problem:"+strings.ToLower(slug), progress)
	if queueErr != nil {
		return
	}
	defer release()
	if !s.problemService.Can(actor.ID, slug, problem.PermissionEdit) {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "problem edit permission required", nil)
		return
	}
	if progress {
		p := uploadProgress{Phase: "saving", FileCount: len(staged)}
		if progressBody != nil {
			p.Bytes = progressInt(progressBody.read)
			if progressBody.total > 0 {
				p.TotalBytes = progressInt(progressBody.total)
			}
		}
		s.publishUploadProgress(r.Context(), actor.ID, uploadID, p)
	}
	uploaded := make([]storage.FileRecord, 0, len(staged))
	for _, staged := range staged {
		content, err := os.ReadFile(staged.temporary)
		contentType := staged.contentType
		if contentType == "" || strings.EqualFold(contentType, "application/octet-stream") {
			if guessed := mime.TypeByExtension(strings.ToLower(path.Ext(staged.name))); guessed != "" {
				contentType = strings.Split(guessed, ";")[0]
			} else if len(content) > 0 {
				contentType = strings.Split(http.DetectContentType(content), ";")[0]
			}
		}
		if err == nil {
			var record *storage.FileRecord
			record, err = s.storageService.PrepareProblemFile(r.Context(), actor.ID, slug, staged.name, string(content), contentType)
			if err == nil {
				uploaded = append(uploaded, *record)
			}
		}
		if err != nil {
			httpx.Fail(w, r, 503, "storage_error", "upload failed; no files were published", nil)
			return
		}
	}
	if progress {
		p := uploadProgress{Phase: "committing", FileCount: len(uploaded)}
		if progressBody != nil {
			p.Bytes = progressInt(progressBody.read)
			if progressBody.total > 0 {
				p.TotalBytes = progressInt(progressBody.total)
			}
		}
		s.publishUploadProgress(r.Context(), actor.ID, uploadID, p)
	}
	if err := s.storageService.CommitProblemFiles(r.Context(), actor.ID, slug, operationID, "upload", "批量上传题目文件", uploaded, s.problemFileWriteGuard(actor.ID, slug)); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"items": uploaded})
}

// problemFileImport pulls a URL server-side into the problem file space
// (题目文件树的「输入链接」上传)：存为 uploadDir 指定目录下的文件，
// 名称取 body.name 或 URL basename，路径经 SanitizeRelPath。
func (s *Server) problemFileImport(w http.ResponseWriter, r *http.Request) {
	releaseIngress, ok := s.acquireUploadIngress(w, r)
	if !ok {
		return
	}
	defer releaseIngress()
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	var input struct {
		URL         string `json:"url"`
		Name        string `json:"name"`
		Dir         string `json:"dir"`
		OperationID string `json:"operationId,omitempty"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.URL) == "" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "url is required", nil)
		return
	}
	operationID, err := parseDriveOperationID(input.OperationID)
	if err != nil {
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
	observer := func(bytes, total int64) {
		if progress {
			p := uploadProgress{Phase: "downloading", FileIndex: 1, FileCount: 1, Bytes: progressInt(bytes)}
			if total > 0 {
				p.TotalBytes = progressInt(total)
			}
			s.publishUploadProgress(r.Context(), actor.ID, uploadID, p)
		}
	}
	fetched, err := s.fetchImportObserved(r.Context(), input.URL, input.Name, observer)
	if err != nil {
		var imp *importError
		if errors.As(err, &imp) {
			httpx.Fail(w, r, imp.status, imp.code, imp.message, imp.details)
			return
		}
		s.writeStorageError(w, r, err)
		return
	}
	// Directory and filename validation precedes the object write.
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = fetched.Name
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
	release, queueErr := s.acquireUploadDestination(w, r, actor.ID, uploadID, "problem:"+strings.ToLower(slug), progress)
	if queueErr != nil {
		return
	}
	defer release()
	if !s.problemService.Can(actor.ID, slug, problem.PermissionEdit) {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "problem edit permission required", nil)
		return
	}
	if progress {
		s.publishUploadProgress(r.Context(), actor.ID, uploadID, uploadProgress{Phase: "saving", FileIndex: 1, FileCount: 1, Bytes: progressInt(fetched.Bytes), TotalBytes: progressInt(fetched.Bytes)})
	}
	record, err := s.storageService.PrepareProblemFile(r.Context(), actor.ID, slug, full, fetched.Content, contentType)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	if progress {
		s.publishUploadProgress(r.Context(), actor.ID, uploadID, uploadProgress{Phase: "committing", FileIndex: 1, FileCount: 1, Bytes: progressInt(fetched.Bytes), TotalBytes: progressInt(fetched.Bytes)})
	}
	if err := s.storageService.CommitProblemFiles(r.Context(), actor.ID, slug, operationID, "import", "从链接导入题目文件", []storage.FileRecord{*record}, s.problemFileWriteGuard(actor.ID, slug)); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"items": []storage.FileRecord{*record}})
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
	err = s.storageService.MoveProblemFiles(r.Context(), actor.ID, slug, []storage.FileMove{{FileID: fileParam(r), Path: target}}, "移动题目文件", s.problemFileWriteGuard(actor.ID, slug))
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"moved": true})
}

// problemFileDelete removes one file from the problem space.
func (s *Server) problemFileDelete(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	s.deleteProblemFileSelection(w, r, slug, []string{fileParam(r)}, "删除题目文件（软删，保留历史）")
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
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMultipartBytes)
	var progressBody *receivingBody
	if progress {
		progressBody = s.trackUploadReceiving(r, actor.ID, uploadID)
	}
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
			if progressBody != nil {
				progressBody.finish()
			}
			break
		}
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "malformed multipart body: "+err.Error(), nil)
			return
		}
		field := part.FormName()
		if field != "file" {
			if fileSeen && (field == "category" || field == "problemSlug") {
				httpx.Fail(w, r, 400, "invalid_input", "category and problemSlug must precede the file", nil)
				return
			}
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
		if fileSeen || !isSupportedPersonalFileCategory(category) {
			httpx.Fail(w, r, 400, "invalid_input", "category must precede exactly one file part", nil)
			return
		}
		if category == storage.TestData {
			if problemSlug == "" || !s.problemService.Can(actor.ID, problemSlug, problem.PermissionEdit) {
				s.writeStorageError(w, r, storage.ErrForbidden)
				return
			}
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
		if len(content) > importMaxBytes {
			httpx.Fail(w, r, 413, "request_too_large", "uploaded file exceeds the 200 MiB limit", nil)
			return
		}
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "file part could not be read: "+err.Error(), nil)
			return
		}
	}
	if !fileSeen || !isSupportedPersonalFileCategory(category) {
		httpx.Fail(w, r, 400, "invalid_input", "category must be testdata, assets, or userdata; a file part is required", nil)
		return
	}
	if int64(len(content)) > importMaxBytes {
		httpx.Fail(w, r, 413, "request_too_large", "uploaded file exceeds the 200 MiB limit", map[string]any{"limit": importMaxBytes, "size": int64(len(content))})
		return
	}
	if category == storage.TestData && (problemSlug == "" || !s.problemService.Can(actor.ID, problemSlug, problem.PermissionEdit)) {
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
	size := int64(len(content))
	s.publishUploadPhase(r, actor.ID, uploadID, progress, "saving", 1, 1, size, size)
	record, err := s.putPersonalFile(r.Context(), category, actor.ID, problemSlug, nameHint, string(content), contentType)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	s.publishUploadPhase(r, actor.ID, uploadID, progress, "committing", 1, 1, size, size)
	httpx.Write(w, r, http.StatusCreated, record)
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
