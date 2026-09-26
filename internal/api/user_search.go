package api

import (
	"net/http"
	"strconv"

	"hsoj/internal/platform/httpx"
)

// userSearch serves GET /users/search: the site-wide user lookup behind
// permission-grant pickers (domain admins, team managers, contest
// inviters).  Requires login; see auth.SearchUsers for the privacy rules
// (display-name substring, email only as an exact whole-query match).
func (s *Server) userSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if len(q) > 128 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "q must be at most 128 characters", map[string]any{"field": "q", "reason": "length"})
		return
	}
	limit := 10
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 20 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "limit must be an integer between 1 and 20", map[string]any{"field": "limit", "reason": "range"})
			return
		}
		limit = parsed
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": s.auth.SearchUsers(q, limit)})
}
