package api

import (
	"net/http"

	"hsoj/internal/audit"
	"hsoj/internal/platform/httpx"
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
