package api

import (
	"archive/zip"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func (s *Server) downloadableFile(actor uuid.UUID, id string) (storage.FileRecord, error) {
	fileID, err := uuid.Parse(id)
	if err != nil {
		return storage.FileRecord{}, storage.ErrInvalid
	}
	if allowed, err := s.judgeService.ArtifactDownloadAllowed(actor, fileID); err != nil || !allowed {
		return storage.FileRecord{}, storage.ErrForbidden
	}
	record, err := s.storageService.Record(id)
	if err != nil {
		return record, err
	}
	if record.Category == storage.TestData || record.Category == storage.ProblemFile {
		if !s.problemService.Can(actor, record.ProblemSlug, problem.PermissionEdit) {
			return record, storage.ErrForbidden
		}
		if _, err := s.problemService.Problem(actor, record.ProblemSlug); err != nil {
			return record, storage.ErrForbidden
		}
		return record, nil
	}
	return s.storageService.AuthorizeDownload(actor, id)
}

// Download the complete selection with one CAPTCHA check, one authorization
// pass and one archive. No per-file URL exchange or token execution is needed.
func (s *Server) downloadFileBatch(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Entries []struct {
			Name   string  `json:"name"`
			FileID string  `json:"fileId,omitempty"`
			Text   *string `json:"text,omitempty"`
		} `json:"entries"`
	}
	if decode(r, &input) != nil || len(input.Entries) == 0 || len(input.Entries) > 500 {
		httpx.Fail(w, r, 400, "invalid_input", "select between 1 and 500 archive entries", nil)
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	names := map[string]bool{}
	var total int64
	for i := range input.Entries {
		e := &input.Entries[i]
		name, err := SanitizeRelPath(e.Name)
		if err != nil || name != e.Name || names[name] || (e.FileID == "") == (e.Text == nil) {
			httpx.Fail(w, r, 400, "invalid_input", "entries require unique safe names and exactly one fileId or text", nil)
			return
		}
		names[name] = true
		if e.FileID != "" {
			record, err := s.downloadableFile(u.ID, e.FileID)
			if err != nil {
				s.writeStorageError(w, r, err)
				return
			}
			total += record.Size
		} else {
			total += int64(len(*e.Text))
		}
		if total > 200<<20 {
			httpx.Fail(w, r, 413, "payload_too_large", "archive content exceeds 200 MiB", nil)
			return
		}
	}
	// Stage the ZIP before committing response headers: any missing object or
	// canceled request produces an error, never a success with a partial archive.
	f, err := os.CreateTemp("", "hsoj-download-*.zip")
	if err != nil {
		httpx.Fail(w, r, 503, "storage_unavailable", "cannot stage download", nil)
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	archive := zip.NewWriter(f)
	for _, e := range input.Entries {
		if r.Context().Err() != nil {
			archive.Close()
			return
		}
		var content string
		if e.Text != nil {
			content = *e.Text
		} else {
			content, err = s.storageService.Get(r.Context(), e.FileID)
			if err != nil {
				archive.Close()
				s.writeStorageError(w, r, err)
				return
			}
		}
		entry, err := archive.Create(e.Name)
		if err == nil {
			_, err = io.Copy(entry, strings.NewReader(content))
		}
		if err != nil {
			archive.Close()
			httpx.Fail(w, r, 503, "storage_unavailable", "cannot create archive", nil)
			return
		}
	}
	if err := archive.Close(); err != nil {
		httpx.Fail(w, r, 503, "storage_unavailable", "cannot finish archive", nil)
		return
	}
	info, err := f.Stat()
	if err != nil {
		httpx.Fail(w, r, 503, "storage_unavailable", "cannot read archive", nil)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="files.zip"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "files.zip", info.ModTime(), f)
}
