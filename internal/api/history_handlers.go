package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/audit"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/store"
)

func (s *Server) adminOperations(w http.ResponseWriter, r *http.Request) {
	filter, err := parseLogFilterOptions(r, false)
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", err.Error(), nil)
		return
	}
	if s.stateStore == nil {
		httpx.Fail(w, r, 503, "database_required", "database is required", nil)
		return
	}
	page, size := parsePageParams(r, 50, 100)
	items, total, err := s.stateStore.FilteredChanges(r.Context(), filter, page, size)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "cannot read operation history", nil)
		return
	}
	options, err := s.stateStore.ChangeActionOptions(r.Context())
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "cannot read operation catalog", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "availableSources": audit.Sources, "availableActions": options, "page": page, "pageSize": size})
}
func (s *Server) adminRollbackOperation(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "changeId"))
	var input struct {
		Reason string `json:"reason"`
	}
	if err != nil || decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		httpx.Fail(w, r, 400, "invalid_input", "operation and reason are required", nil)
		return
	}
	if s.stateStore == nil {
		httpx.Fail(w, r, 503, "database_required", "database is required", nil)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	err = s.stateStore.RollbackChange(r.Context(), id, actor.ID, input.Reason)
	switch {
	case errors.Is(err, store.ErrChangeNotFound):
		httpx.Fail(w, r, 404, "not_found", "operation not found", nil)
	case errors.Is(err, store.ErrEvidenceOnly):
		httpx.Fail(w, r, 409, "history_evidence_only", "restore through the converted resource history", nil)
	case errors.Is(err, store.ErrHistoryConflict):
		httpx.Fail(w, r, 409, "history_conflict", "affected data has changed; restore its current revision instead", nil)
	case err != nil:
		httpx.Fail(w, r, 500, "database_error", "rollback failed", nil)
	default:
		httpx.Write(w, r, 200, map[string]any{"restored": true})
	}
}
