package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
)

func (s *Server) transferProblemOwnership(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	if !actor.IsSiteOwner || !actor.IsActive || actor.Role != "admin" {
		s.writeProblemError(w, r, problem.ErrUnauthorized)
		return
	}
	var input problem.TransferOwnershipInput
	if decode(r, &input) != nil {
		s.writeProblemError(w, r, problem.ErrInvalidInput)
		return
	}
	result, err := s.problemService.TransferOwnership(actor.ID, chi.URLParam(r, "slug"), input)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}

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
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items, "revision": input.ExpectedRevision + 1})
}

func (s *Server) updateProblemACLSettings(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	var input struct {
		ExpectedRevision         int    `json:"expectedRevision"`
		TestdataDownloadsEnabled *bool  `json:"testdataDownloadsEnabled"`
		Reason                   string `json:"reason"`
	}
	if decode(r, &input) != nil || input.TestdataDownloadsEnabled == nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid problem ACL settings", nil)
		return
	}
	data, err := s.problemService.SetTestdataDownloadsEnabled(actor.ID, chi.URLParam(r, "slug"), input.ExpectedRevision, *input.TestdataDownloadsEnabled, input.Reason)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, data)
}

func (s *Server) problemACL(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	data, err := s.problemService.ACL(actor.ID, chi.URLParam(r, "slug"))
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, data)
}
