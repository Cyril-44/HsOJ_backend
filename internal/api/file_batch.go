package api

import (
	"archive/zip"
	"context"
	"io"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

func (s *Server) downloadableFile(actor uuid.UUID, id string) (storage.FileRecord, error) {
	fileID, err := uuid.Parse(id)
	if err != nil {
		return storage.FileRecord{}, storage.ErrInvalid
	}
	artifact, allowed, bypassOwner, err := s.judgeService.ArtifactDownloadDecision(actor, fileID)
	if err != nil || artifact && !allowed {
		return storage.FileRecord{}, storage.ErrForbidden
	}
	record, err := s.storageService.Record(id)
	if err != nil {
		return record, err
	}
	// A UUID recognized by the judge domain must resolve to the dedicated
	// private category. Never let a stale/mismatched judge registry entry fall
	// through to generic public-asset or owner authorization.
	if artifact {
		owner, problemID, slug, contestID, kind, recognized, scopeErr := s.judgeService.ArtifactStorageScope(fileID)
		if scopeErr != nil || !recognized || !allowed || kind == "" || record.OwnerID != owner || record.ProblemSlug != slug || (record.Category != storage.JudgeArtifact && record.Category != storage.UserData) {
			return storage.FileRecord{}, storage.ErrForbidden
		}
		if record.Category == storage.UserData && actor != owner && !bypassOwner {
			return storage.FileRecord{}, storage.ErrForbidden
		}
		protectedOutput := kind == "output" || kind == "stageAOutput" || kind == "stderr" || kind == "feed"
		// Temporary runs have no problem ACL or testcase-download setting; the
		// judge decision above already limits them to their owner/admin.
		if contestID == uuid.Nil && problemID != uuid.Nil && protectedOutput && !s.problemService.CanDownloadSubmissionTestdataIDTx(nil, actor, problemID) {
			return storage.FileRecord{}, storage.ErrForbidden
		}
		return record, nil
	}
	if record.Category == storage.JudgeArtifact {
		return storage.FileRecord{}, storage.ErrForbidden
	}
	if record.Category == storage.TestData || record.Category == storage.ProblemFile {
		if !s.problemService.CanDownloadBoundFile(actor, fileID, record.ProblemSlug) {
			return record, storage.ErrForbidden
		}
		return record, nil
	}
	// Statement attachments are served only through a problem-scoped route.
	// A UUID supplied to the generic raw/batch endpoints must not turn a
	// problem binding into an implicit public asset grant.
	if record.Category == storage.Assets && s.storageService.IsProblemBoundStatementAttachment(context.Background(), id) {
		return record, storage.ErrForbidden
	}
	return s.storageService.AuthorizeDownload(actor, id)
}

// Download the complete selection with one CAPTCHA check, one authorization
// pass and one archive. No per-file URL exchange or token execution is needed.
func (s *Server) downloadFileBatch(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Entries []struct {
			Name      string  `json:"name"`
			FileID    string  `json:"fileId,omitempty"`
			Text      *string `json:"text,omitempty"`
			Directory bool    `json:"directory,omitempty"`
		} `json:"entries"`
		DriveEntryIDs []string `json:"driveEntryIds,omitempty"`
	}
	if decode(r, &input) != nil || (len(input.Entries) == 0) == (len(input.DriveEntryIDs) == 0) || len(input.Entries) > 500 || len(input.DriveEntryIDs) > 500 {
		httpx.Fail(w, r, 400, "invalid_input", "select between 1 and 500 archive entries", nil)
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	type archiveItem struct {
		Name      string
		FileID    string
		Text      *string
		Directory bool
	}
	items := make([]archiveItem, 0)
	if len(input.DriveEntryIDs) > 0 {
		seenIDs := map[string]bool{}
		for _, id := range input.DriveEntryIDs {
			if id == "" || seenIDs[id] {
				httpx.Fail(w, r, 400, "invalid_input", "driveEntryIds must be unique", nil)
				return
			}
			seenIDs[id] = true
		}
		selected, err := s.storageService.DriveSelection(r.Context(), u.ID, u.DisplayName, input.DriveEntryIDs)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		if len(selected) == 0 {
			httpx.Fail(w, r, 400, "invalid_input", "the selected drive entries are empty", nil)
			return
		}
		for _, entry := range selected {
			items = append(items, archiveItem{Name: entry.Path, FileID: entry.FileID, Directory: entry.Kind == storage.TreeDirectory})
		}
	} else {
		for _, e := range input.Entries {
			items = append(items, archiveItem{Name: e.Name, FileID: e.FileID, Text: e.Text, Directory: e.Directory})
		}
	}
	names := map[string]bool{}
	kinds := make(map[string]bool, len(items))
	var total int64
	fileCount := 0
	if len(items) > 5000 {
		httpx.Fail(w, r, 413, "payload_too_large", "archive exceeds 5000 entries", nil)
		return
	}
	for i := range items {
		e := &items[i]
		if !storage.ValidTreeEntryPath(e.Name) || names[e.Name] || e.Directory && (e.FileID != "" || e.Text != nil) || !e.Directory && (e.FileID == "") == (e.Text == nil) {
			httpx.Fail(w, r, 400, "invalid_input", "entries require unique safe paths and either a directory or exactly one fileId/text", nil)
			return
		}
		names[e.Name] = true
		kinds[e.Name] = e.Directory
		if e.Directory {
			continue
		}
		fileCount++
		if fileCount > 500 {
			httpx.Fail(w, r, 413, "payload_too_large", "archive exceeds 500 files", nil)
			return
		}
		if e.FileID != "" {
			record, err := s.downloadableFile(u.ID, e.FileID)
			if err != nil {
				s.writeStorageError(w, r, err)
				return
			}
			if record.Size < 0 {
				httpx.Fail(w, r, 400, "invalid_input", "invalid file metadata", nil)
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
	// A regular file cannot also be the parent of another ZIP path. Explicit
	// directory entries may contain descendants; absent parents remain implicit.
	for name := range kinds {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if isDirectory, exists := kinds[parent]; exists && !isDirectory {
				httpx.Fail(w, r, 400, "invalid_input", "a file path cannot contain child entries", nil)
				return
			}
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
	for _, e := range items {
		if r.Context().Err() != nil {
			archive.Close()
			return
		}
		if e.Directory {
			header := &zip.FileHeader{Name: e.Name + "/", Method: zip.Store}
			header.SetMode(os.ModeDir | 0o755)
			if _, err := archive.CreateHeader(header); err != nil {
				archive.Close()
				httpx.Fail(w, r, 503, "storage_unavailable", "cannot create archive", nil)
				return
			}
			continue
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
