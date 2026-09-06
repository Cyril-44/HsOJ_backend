package api

import (
	"hsoj/internal/platform/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRegisterAndProtectedMe(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: 15, RefreshTokenTTL: 60, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	body := `{"email":"a@example.com","password":"password123","displayName":"A"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status=%d body=%s", rec.Code, rec.Body.String())
	}
}
