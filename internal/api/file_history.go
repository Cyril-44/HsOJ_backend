package api

import (
	"database/sql"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func (s *Server) problemFileWriteGuard(actor uuid.UUID, slug string) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		if !s.problemService.CanInTransaction(tx, actor, slug, problem.PermissionEdit) {
			return storage.ErrForbidden
		}
		return nil
	}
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
