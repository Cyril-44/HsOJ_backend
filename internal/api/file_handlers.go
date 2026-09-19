package api

import (
	"context"
	"encoding/base64"
	"net/http"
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
		if s.stateStore != nil {
			s.syncAuthUsers(r.Context())
		}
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
	if s.stateStore != nil {
		s.syncAuthUsers(r.Context())
	}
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
