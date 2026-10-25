package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func (s *Server) problemFileWriteGuard(actor uuid.UUID, slug string) func() error {
	return func() error {
		if !s.problemService.Can(actor, slug, problem.PermissionEdit) {
			return storage.ErrForbidden
		}
		return nil
	}
}

func (s *Server) problemFileHistory(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	before := int64(0)
	limit := 30
	if raw := r.URL.Query().Get("before"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		before = n
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		limit = n
	}
	page, err := s.storageService.ProblemFileHistory(r.Context(), slug, before, limit)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, page)
}
func (s *Server) problemFileHistoryDetail(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "operationId"))
	if err != nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	detail, err := s.storageService.ProblemFileHistoryDetail(r.Context(), slug, id)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, detail)
}
func (s *Server) problemFileRestore(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "operationId"))
	if err != nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	var input struct {
		Reason           string `json:"reason"`
		ExpectedRevision *int64 `json:"expectedRevision"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 || input.ExpectedRevision == nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if err = s.storageService.RestoreProblemFiles(r.Context(), actor.ID, slug, id, *input.ExpectedRevision, strings.TrimSpace(input.Reason), s.problemFileWriteGuard(actor.ID, slug)); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"restored": true})
}
func (s *Server) problemFileMoveBatch(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	var input struct {
		Moves  []storage.FileMove `json:"moves"`
		Reason string             `json:"reason"`
	}
	if decode(r, &input) != nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	if strings.TrimSpace(input.Reason) == "" {
		input.Reason = "移动题目文件"
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if err := s.storageService.MoveProblemFiles(r.Context(), actor.ID, slug, input.Moves, input.Reason, s.problemFileWriteGuard(actor.ID, slug)); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"moved": true})
}
