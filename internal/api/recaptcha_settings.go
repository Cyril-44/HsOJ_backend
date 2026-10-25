package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"hsoj/internal/platform/httpx"
	"hsoj/internal/recaptcha"
)

type captchaVerifiedKey struct{}

func (s *Server) recaptchaPolicy(w http.ResponseWriter, r *http.Request) {
	revision, err := s.recaptcha.Current(r.Context())
	if err != nil {
		httpx.Fail(w, r, 503, "database_error", "cannot read verification policy", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var visible any = revision
	if r.URL.Path == "/security/recaptcha-policy" {
		visible = map[string]any{"revisionNo": revision.RevisionNo, "enabled": revision.Enabled}
	}
	httpx.Write(w, r, 200, map[string]any{"revision": visible, "catalog": recaptcha.Catalog, "groups": recaptcha.Groups, "deploymentEnabled": s.cfg.RecaptchaEnabled})
}
func (s *Server) recaptchaHistory(w http.ResponseWriter, r *http.Request) {
	items, err := s.recaptcha.History(r.Context())
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "cannot read verification history", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items})
}
func (s *Server) updateRecaptcha(w http.ResponseWriter, r *http.Request) {
	s.writeRecaptcha(w, r, false)
}
func (s *Server) restoreRecaptcha(w http.ResponseWriter, r *http.Request) {
	s.writeRecaptcha(w, r, true)
}
func (s *Server) writeRecaptcha(w http.ResponseWriter, r *http.Request, restore bool) {
	var input struct {
		Enabled        map[string]*bool `json:"enabled"`
		BaseRevisionNo *int             `json:"baseRevisionNo"`
		Reason         string           `json:"reason"`
	}
	var parseErr error
	if restore {
		var restoreInput struct {
			BaseRevisionNo *int   `json:"baseRevisionNo"`
			Reason         string `json:"reason"`
		}
		parseErr = decode(r, &restoreInput)
		input.BaseRevisionNo = restoreInput.BaseRevisionNo
		input.Reason = restoreInput.Reason
	} else {
		parseErr = decode(r, &input)
	}
	if parseErr != nil || input.BaseRevisionNo == nil {
		httpx.Fail(w, r, 400, "invalid_input", "baseRevisionNo, reason and valid operation selections are required", nil)
		return
	}
	enabled := map[string]bool{}
	for key, value := range input.Enabled {
		if value == nil {
			httpx.Fail(w, r, 400, "invalid_input", "operation selections must be booleans", nil)
			return
		}
		enabled[key] = *value
	}
	var revisionID *uuid.UUID
	if restore {
		id, err := uuid.Parse(chi.URLParam(r, "revisionId"))
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "invalid revision", nil)
			return
		}
		revisionID = &id
	}
	actor, _ := s.auth.ContextUser(r.Context())
	revision, err := s.recaptcha.Update(r.Context(), actor.ID, enabled, *input.BaseRevisionNo, input.Reason, revisionID)
	switch {
	case errors.Is(err, recaptcha.ErrConflict):
		httpx.Fail(w, r, 409, "history_conflict", err.Error(), nil)
	case errors.Is(err, recaptcha.ErrInvalid):
		httpx.Fail(w, r, 400, "invalid_input", err.Error(), nil)
	case errors.Is(err, recaptcha.ErrNotFound):
		httpx.Fail(w, r, 404, "not_found", err.Error(), nil)
	case err != nil:
		httpx.Fail(w, r, 500, "database_error", "cannot write verification policy", nil)
	default:
		httpx.Write(w, r, 200, revision)
	}
}
