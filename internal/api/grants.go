package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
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
func (s *Server) problemACLHistory(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	page, size := parsePageParams(r, 20, 100)
	items, total, err := s.problemService.ACLHistory(actor.ID, chi.URLParam(r, "slug"), page, size)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
}
func (s *Server) restoreProblemACL(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	var input struct {
		ExpectedRevision int    `json:"expectedRevision"`
		Reason           string `json:"reason"`
	}
	if err != nil || decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid ACL restore", nil)
		return
	}
	data, err := s.problemService.RestoreACL(actor.ID, chi.URLParam(r, "slug"), id, input.ExpectedRevision, input.Reason)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, data)
}

func (s *Server) problemACLHistoryDetail(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil {
		s.writeProblemError(w, r, problem.ErrInvalidInput)
		return
	}
	data, err := s.problemService.ACLHistoryDetail(actor.ID, chi.URLParam(r, "slug"), id)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, data)
}
