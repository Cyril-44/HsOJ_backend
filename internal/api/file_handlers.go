package api

import (
	"context"
	"encoding/base64"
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
		// their problem's testdata by default; the per-file download
		// policies gate ordinary readers only.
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
	if decode(r, &input) != nil || (input.Content == nil) == (input.ContentBase64 == nil) || (input.Category != storage.TestData && input.Category != storage.Assets) {
		httpx.Fail(w, r, 400, "invalid_input", "category must be testdata or assets; provide exactly one of content/contentBase64", nil)
		return
	}
	if input.Category == storage.TestData && (input.ProblemSlug == "" || !s.problemService.CanManage(actor.ID, input.ProblemSlug)) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	content, err := fileContent(input.Content, input.ContentBase64)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	save := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record, err := s.storageService.Put(r.Context(), input.Category, actor.ID, input.ProblemSlug, content, input.ContentType)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		httpx.Write(w, r, http.StatusCreated, record)
	})
	if input.Category == storage.Assets {
		save.ServeHTTP(w, r)
	} else {
		s.requireRecaptcha("file_write", true)(save).ServeHTTP(w, r)
	}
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

func (s *Server) downloadPolicy(w http.ResponseWriter, r *http.Request) {
	record, ok := s.managedTestdata(w, r)
	if !ok {
		return
	}
	policies, err := s.storageService.DownloadPolicies(record.ID)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	allowed := false
	if len(policies) > 0 {
		allowed = policies[len(policies)-1].Allowed
	}
	httpx.Write(w, r, 200, map[string]any{"fileId": record.ID, "allowed": allowed, "revisions": policies})
}

func (s *Server) updateDownloadPolicy(w http.ResponseWriter, r *http.Request) {
	record, ok := s.managedTestdata(w, r)
	if !ok {
		return
	}
	var input struct {
		Allowed *bool  `json:"allowed"`
		Reason  string `json:"reason"`
	}
	if decode(r, &input) != nil || input.Allowed == nil {
		httpx.Fail(w, r, 400, "invalid_input", "allowed and reason required", nil)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	policy, err := s.storageService.SetDownloadPolicy(r.Context(), actor.ID, record.ID, *input.Allowed, input.Reason)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, policy)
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
