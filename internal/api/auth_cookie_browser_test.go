package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

// Opt in with HSOJ_BROWSER_SESSIONS=1 after installing web's Playwright.
// Only isolated fixtures are used; no production database or account is opened.
func TestProductionRefreshCookieInBrowser(t *testing.T) {
	if os.Getenv("HSOJ_BROWSER_SESSIONS") != "1" {
		t.Skip("set HSOJ_BROWSER_SESSIONS=1; requires sibling web/ node_modules and Chromium")
	}
	type fixture struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	var fixtures []fixture
	for _, mode := range []string{"http", "https", "proxy"} {
		s := New(config.Config{
			AppEnv: "production", AuthTrustedProxyCIDRs: []string{"127.0.0.0/8", "::1/128"},
			JWTAccessSecret:  "isolated-browser-access-secret-32-bytes",
			JWTRefreshSecret: "isolated-browser-refresh-secret-32-bytes",
			AccessTokenTTL:   2 * time.Second, RefreshTokenTTL: 30 * 24 * time.Hour,
		})
		closeFixture(t, s)
		router := s.Router()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				r.URL.Path = strings.TrimPrefix(r.URL.Path, "/api")
				router.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte("<!doctype html><title>Isolated login persistence fixture</title>"))
		})
		var server *httptest.Server
		switch mode {
		case "http":
			server = httptest.NewServer(handler)
		case "https":
			server = httptest.NewTLSServer(handler)
		case "proxy":
			backend := httptest.NewServer(handler)
			t.Cleanup(backend.Close)
			target, _ := url.Parse(backend.URL)
			proxy := httputil.NewSingleHostReverseProxy(target)
			server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Header.Set("X-Forwarded-Proto", "https")
				proxy.ServeHTTP(w, r)
			}))
		}
		t.Cleanup(server.Close)
		fixtureURL := strings.Replace(server.URL, "127.0.0.1", mode+".hsoj-cookie.test", 1)
		fixtures = append(fixtures, fixture{Name: mode, URL: fixtureURL})
	}
	data, err := json.Marshal(fixtures)
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("../../../web/ci/browser/refresh-cookie-protocol.mjs")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", script)
	cmd.Env = append(os.Environ(), "HSOJ_COOKIE_FIXTURES="+string(data))
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real browser session regression failed: %v\n%s", err, output)
	}
	t.Log(string(output))
}
