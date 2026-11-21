package api

import (
	"errors"
	"net/http"
	"time"

	"hsoj/internal/auth"
	"hsoj/internal/platform/httpx"
)

func (s *Server) loginSettings(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, http.StatusOK, s.auth.LoginSettings())
}

func (s *Server) updateLoginSettings(w http.ResponseWriter, r *http.Request) {
	var input struct {
		PersistenceDays     int    `json:"persistenceDays"`
		RegistrationEnabled *bool  `json:"registrationEnabled"`
		ExpectedRevision    int    `json:"expectedRevision"`
		Reason              string `json:"reason"`
	}
	if decode(r, &input) != nil || input.RegistrationEnabled == nil {
		httpx.Fail(w, r, 400, "invalid_input", "persistenceDays must be an integer", nil)
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	revision, err := s.auth.UpdateLoginSettings(u.ID, auth.LoginSettingsInput{ExpectedRevision: input.ExpectedRevision, PersistenceDays: input.PersistenceDays, RegistrationEnabled: *input.RegistrationEnabled, Reason: input.Reason})
	s.writeLoginSettings(w, r, revision, err)
}

func (s *Server) writeLoginSettings(w http.ResponseWriter, r *http.Request, revision auth.LoginSettingsRevision, err error) {
	if errors.Is(err, auth.ErrSettingsConflict) {
		httpx.Fail(w, r, 409, "revision_conflict", "authentication settings changed", nil)
		return
	}
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "persistenceDays must be between 1 and 3650 and reason must be provided", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, revision)
}

func (s *Server) authCapabilities(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.Write(w, r, 200, map[string]any{"registrationEnabled": s.auth.RegistrationEnabled()})
}

func (s *Server) requireRegistrationOpen(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.auth.RegistrationEnabled() {
			httpx.Fail(w, r, 403, "registration_closed", "registration is closed", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie("refresh_token"); err == nil {
		s.auth.RevokeRefreshToken(cookie.Value)
	}
	s.expireRefreshCookie(w, r, "/")
	s.expireRefreshCookie(w, r, "/auth")
	httpx.Write(w, r, http.StatusOK, map[string]any{"loggedOut": true})
}

func (s *Server) expireRefreshCookie(w http.ResponseWriter, r *http.Request, path string) {
	http.SetCookie(w, &http.Cookie{Name: "refresh_token", Path: path, HttpOnly: true, Secure: s.secureRefreshCookie(r), SameSite: http.SameSiteLaxMode, MaxAge: -1, Expires: time.Unix(1, 0)})
}
