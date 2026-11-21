package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

func TestFavoriteRoutesRequireLoginAndFailClosedWithoutDatabase(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "favorites-test-a", JWTRefreshSecret: "favorites-test-r"})
	for _, path := range []string{"/personal/favorites", "/personal/favorites/status?path=%2Fproblems%2Fabc"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	_, token, err := s.auth.Register("favorites-no-db@example.test", "password1234", "Favorites")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/personal/favorites", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "social_unavailable") {
		t.Fatalf("authenticated read without DB must fail gracefully: %d %s", rec.Code, rec.Body.String())
	}
}
