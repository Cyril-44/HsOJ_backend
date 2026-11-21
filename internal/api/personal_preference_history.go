package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
)

func (s *Server) preferencesHistory(w http.ResponseWriter, r *http.Request) {
	user, _ := s.auth.ContextUser(r.Context())
	revisions, ok := s.auth.PreferencesHistory(user.ID)
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "preferences history not found", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": revisions})
}

func (s *Server) preferencesHistoryDetail(w http.ResponseWriter, r *http.Request) {
	user, _ := s.auth.ContextUser(r.Context())
	revisionID, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid preference revision id", nil)
		return
	}
	revision, ok := s.auth.PreferenceHistoryDetail(user.ID, revisionID)
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "preference revision not found", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, revision)
}

func (s *Server) restorePreferences(w http.ResponseWriter, r *http.Request) {
	user, _ := s.auth.ContextUser(r.Context())
	revisionID, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid preference revision id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid preference restore request", nil)
		return
	}
	revision, err := s.auth.RestorePreferences(user.ID, revisionID, input.Reason)
	if err != nil {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "preference revision not found", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, revision)
}
