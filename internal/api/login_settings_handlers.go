package api

import (
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/audit"
	"hsoj/internal/auth"
	"hsoj/internal/platform/httpx"
)

func (s *Server) loginSettings(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, http.StatusOK, s.auth.LoginSettings())
}

func (s *Server) loginSettingsHistory(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": s.auth.LoginSettingsHistory()})
}

func (s *Server) updateLoginSettings(w http.ResponseWriter, r *http.Request) {
	var input struct {
		PersistenceDays int    `json:"persistenceDays"`
		Reason          string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "persistenceDays must be an integer", nil)
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	revision, err := s.auth.UpdateLoginSettings(u.ID, input.PersistenceDays, input.Reason)
	s.writeLoginSettings(w, r, revision, err, "login_settings_update")
}

func (s *Server) restoreLoginSettings(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	var input struct {
		Reason string `json:"reason"`
	}
	if err != nil || decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid settings revision", nil)
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	revision, err := s.auth.RestoreLoginSettings(u.ID, id, input.Reason)
	s.writeLoginSettings(w, r, revision, err, "login_settings_restore")
}

func (s *Server) writeLoginSettings(w http.ResponseWriter, r *http.Request, revision auth.LoginSettingsRevision, err error, action string) {
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "persistenceDays must be between 1 and 3650 and the revision must exist", nil)
		return
	}
	s.auditLog.Record(audit.SourceAdmin, action, revision.ChangedBy, "login_settings", revision.ID.String(),
		fmt.Sprintf("登录持久化调整为 %d 天", revision.PersistenceDays), revision.Reason,
		map[string]any{"persistenceDays": revision.PersistenceDays, "revisionNo": revision.RevisionNo})
	httpx.Write(w, r, http.StatusOK, revision)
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
