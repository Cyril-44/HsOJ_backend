package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
)

func (s *Server) batchProblemGrants(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	var input problem.BatchGrantInput
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid problem grants", nil)
		return
	}
	items, err := s.problemService.BatchGrants(actor.ID, chi.URLParam(r, "slug"), input)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
}
