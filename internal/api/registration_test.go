package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/auth"
)

func TestRegistrationClosurePrecedesVerificationAndIdempotency(t *testing.T) {
	s := loginPersistenceServer()
	closeFixture(t, s)
	admin, access, err := s.auth.Register("registration-owner@example.test", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.NewString()
	register := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(body))
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()

		s.Router().ServeHTTP(w, r)
		return w
	}
	body := `{"email":"registered@example.test","password":"password1234","displayName":"Member"}`
	if w := register(body); w.Code != 201 {
		t.Fatalf("initial registration: %d", w.Code)
	}
	current := s.auth.LoginSettings()
	closed, err := s.auth.UpdateLoginSettings(admin.ID, auth.LoginSettingsInput{ExpectedRevision: current.RevisionNo, PersistenceDays: 30, RegistrationEnabled: false, Reason: "close registration"})
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.RecaptchaEnabled = true
	for _, payload := range []string{body, `invalid JSON`} {
		w := register(payload)
		if w.Code != 403 || !strings.Contains(w.Body.String(), `"registration_closed"`) {
			t.Fatalf("closed gate: %d %s", w.Code, w.Body.String())
		}
	}
	if _, _, err := s.auth.Register("late@example.test", "password1234", "Late"); err != auth.ErrRegistrationClosed {
		t.Fatal("account service bypassed the registration gate")
	}
	s.cfg.RecaptchaEnabled = false
	if _, _, err := s.auth.Login(admin.Email, "password1234"); err != nil {
		t.Fatal("closure blocked login")
	}
	if w := doJSON(t, s, http.MethodGet, "/auth/capabilities", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"registrationEnabled":false`) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("stale public capabilities")
	}
	if _, err := s.auth.UpdateLoginSettings(admin.ID, auth.LoginSettingsInput{ExpectedRevision: current.RevisionNo, PersistenceDays: 7, RegistrationEnabled: true, Reason: "stale write"}); err != auth.ErrSettingsConflict {
		t.Fatal("stale settings overwrote closure")
	}
	if _, err := s.auth.UpdateLoginSettings(admin.ID, auth.LoginSettingsInput{ExpectedRevision: closed.RevisionNo, PersistenceDays: closed.PersistenceDays, RegistrationEnabled: true, Reason: "reopen registration"}); err != nil {
		t.Fatal(err)
	}
	if !s.auth.RegistrationEnabled() || s.auth.LoginSettings().RevisionNo != closed.RevisionNo+1 {
		t.Fatal("current registration setting did not update")
	}
	if w := doJSON(t, s, http.MethodGet, "/users/"+admin.ID.String()+"/profile", access, ""); w.Code != 200 || strings.Contains(w.Body.String(), "profileVisibility") {
		t.Fatal("profile is not uniformly visible to signed-in users")
	}
	if w := doJSON(t, s, http.MethodGet, "/users/"+admin.ID.String()+"/profile", "", ""); w.Code != 401 {
		t.Fatal("anonymous profile read was permitted")
	}
}
