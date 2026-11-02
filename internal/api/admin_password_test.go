package api

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
)

func TestAdminPasswordReset(t *testing.T) { checkAdminPasswordReset(t, fixServer(t)) }

func TestSQLAdminPasswordReset(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, JWTAccessSecret: "password-fixture-a", JWTRefreshSecret: "password-fixture-r", AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour})
	closeFixture(t, s)
	checkAdminPasswordReset(t, s)
}

func checkAdminPasswordReset(t *testing.T, s *Server) {
	t.Helper()
	admin, credential := fixUser(t, s, uuid.NewString()+"@example.test")
	if err := s.auth.SetRole(admin, "admin"); err != nil {
		t.Fatal(err)
	}
	email := uuid.NewString() + "@example.test"
	target, token := fixUser(t, s, email)
	user, _, err := s.auth.Login(email, "password1234")
	if err != nil {
		t.Fatal(err)
	}
	refresh := s.auth.NewRefreshToken(user)
	path := "/admin/users/" + target.String() + "/password"
	reset := func(path, token, password, reason string, want int) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"newPassword": password, "reason": reason})
		response := doJSON(t, s, http.MethodPatch, path, token, string(body))
		if response.Code != want {
			t.Fatalf("password update: got %d wanted %d: %s", response.Code, want, response.Body.String())
		}
		if strings.Contains(response.Body.String(), password) && len(password) > 8 {
			t.Fatal("response contains password")
		}
	}
	password := "replacement-password-fixture"
	reset(path, token, password, "not an administrator", 403)
	reset("/admin/users/"+admin.String()+"/password", credential, password, "self", 403)
	reset(path, credential, "short", "invalid length", 400)
	reset(path, credential, strings.Repeat("中", 25), "over 72 UTF-8 bytes", 400)
	reset(path, credential, password, " ", 400)
	if _, _, err = s.auth.Login(email, "password1234"); err != nil {
		t.Fatal("invalid requests modified password")
	}
	reset(path, credential, password, "requested account recovery", 200)
	if _, _, err = s.auth.Login(email, "password1234"); err == nil {
		t.Fatal("old password still works")
	}
	if _, _, err = s.auth.Login(email, password); err != nil {
		t.Fatal("new password rejected", err)
	}
	if _, _, err = s.auth.RotateRefreshToken(refresh); err == nil {
		t.Fatal("old refresh session survived password change")
	}
	response := doJSON(t, s, "GET", "/admin/logs?sources=admin", credential, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), "password_reset") {
		t.Fatal("password reset missing from audit", response.Body.String())
	}
	if strings.Contains(response.Body.String(), password) || strings.Contains(response.Body.String(), "password_hash") || strings.Contains(response.Body.String(), "$2a$") {
		t.Fatal("audit response contains password material")
	}
	if s.stateStore != nil {
		other := New(config.Config{DatabaseURL: os.Getenv("LIVE_DATABASE_URL"), JWTAccessSecret: "password-fixture-a", JWTRefreshSecret: "password-fixture-r"})
		closeFixture(t, other)
		if _, _, err = other.auth.Login(email, password); err != nil {
			t.Fatal("password unavailable to another instance", err)
		}
		if _, _, err = other.auth.RotateRefreshToken(refresh); err == nil {
			t.Fatal("revoked refresh session accepted by another instance")
		}
	}
}
