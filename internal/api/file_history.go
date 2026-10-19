package api

import (
	"net/http"
	"strings"

	"hsoj/internal/platform/httpx"
)

func (s *Server) problemFileHistory(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	files, err := s.storageService.ProblemFileHistory(slug)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "cannot read file history", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": files})
}
func (s *Server) problemFileRestore(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	var input struct {
		Reason   string `json:"reason"`
		Revision int64  `json:"revision"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		httpx.Fail(w, r, 400, "invalid_input", "restore reason is required", nil)
		return
	}
	file, err := s.storageService.RestoreProblemFileMetadata(r.Context(), slug, fileParam(r), input.Revision)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	s.auditLog.Record("problem", "file_restore", actor.ID, "file", file.ID, "restore problem file", input.Reason, map[string]any{"problemSlug": slug, "path": file.Path})
	httpx.Write(w, r, 200, file)
}

func (s *Server) problemFileMetadataHistory(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	rows, err := s.storageService.ProblemFileMetadataHistory(r.Context(), slug, fileParam(r))
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": rows})
}
