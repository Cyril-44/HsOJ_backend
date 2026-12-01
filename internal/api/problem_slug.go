package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
)

func (s *Server) renameProblem(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	var input problem.RenameProblemInput
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid problem slug change request", nil)
		return
	}
	input.Reason = strings.TrimSpace(input.Reason)
	setOperationAuditActor(r, actor.ID)
	setOperationAuditReason(r, input.Reason)
	result, err := s.problemService.RenameProblem(actor.ID, chi.URLParam(r, "slug"), input)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}
