package api

import (
	"errors"
	"net/http"

	contract "hsoj/api"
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
	if r.URL.Path == "/auth/recaptcha-policy" {
		visible = map[string]any{"revisionNo": revision.RevisionNo, "enabled": revision.Enabled}
	}
	httpx.Write(w, r, 200, map[string]any{"revision": visible, "catalog": contract.Catalog(), "deploymentEnabled": s.cfg.RecaptchaEnabled})
}
func (s *Server) updateRecaptcha(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Enabled        map[string]*bool `json:"enabled"`
		BaseRevisionNo *int             `json:"baseRevisionNo"`
		Reason         string           `json:"reason"`
	}
	if decode(r, &input) != nil || input.BaseRevisionNo == nil {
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
	actor, _ := s.auth.ContextUser(r.Context())
	revision, err := s.recaptcha.Update(r.Context(), actor.ID, enabled, *input.BaseRevisionNo, input.Reason)
	switch {
	case errors.Is(err, recaptcha.ErrConflict):
		httpx.Fail(w, r, 409, "revision_conflict", err.Error(), nil)
	case errors.Is(err, recaptcha.ErrInvalid):
		httpx.Fail(w, r, 400, "invalid_input", err.Error(), nil)
	case err != nil:
		httpx.Fail(w, r, 500, "database_error", "cannot write verification policy", nil)
	default:
		httpx.Write(w, r, 200, revision)
	}
}
