package api

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

func TestRefreshCookieUsesRequestTransport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		peer   string
		proto  []string
		trust  []string
		tls    bool
		secure bool
	}{
		{name: "production HTTP", peer: "127.0.0.1:1234"},
		{name: "direct TLS", peer: "192.0.2.1:1234", tls: true, secure: true},
		{name: "TLS ignores forwarded HTTP", peer: "127.0.0.1:1234", tls: true, proto: []string{"http"}, secure: true},
		{name: "trusted TLS proxy", peer: "127.0.0.1:1234", trust: []string{"127.0.0.0/8"}, proto: []string{"https"}, secure: true},
		{name: "IPv6 proxy", peer: "[::1]:1234", trust: []string{"::1/128"}, proto: []string{"https"}, secure: true},
		{name: "mapped IPv4 proxy", peer: "[::ffff:127.0.0.1]:1234", trust: []string{"127.0.0.0/8"}, proto: []string{"HTTPS"}, secure: true},
		{name: "configured private proxy", peer: "10.0.0.2:1234", trust: []string{"10.0.0.2/32"}, proto: []string{"https"}, secure: true},
		{name: "HTTP proxy", peer: "127.0.0.1:1234", trust: []string{"127.0.0.0/8"}, proto: []string{"http"}},
		{name: "untrusted protocol header", peer: "192.0.2.1:1234", trust: []string{"127.0.0.0/8"}, proto: []string{"https"}},
		{name: "disabled proxy trust", peer: "127.0.0.1:1234", proto: []string{"https"}},
		{name: "multiple protocol headers", peer: "127.0.0.1:1234", trust: []string{"127.0.0.0/8"}, proto: []string{"https", "http"}},
		{name: "protocol chain", peer: "127.0.0.1:1234", trust: []string{"127.0.0.0/8"}, proto: []string{"https, http"}},
		{name: "missing peer port", peer: "127.0.0.1", trust: []string{"127.0.0.0/8"}, proto: []string{"https"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := loginPersistenceServer()
			closeFixture(t, s)
			s.cfg.AppEnv = "production"
			s.cfg.AuthTrustedProxyCIDRs = tc.trust
			r := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
			r.RemoteAddr = tc.peer
			r.Header["X-Forwarded-Proto"] = tc.proto
			// Client-controlled URL/forwarding fields must not establish trust.
			r.URL.Scheme = "https"
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
			r.Header.Set("Forwarded", "proto=https")
			if tc.tls {
				r.TLS = &tls.ConnectionState{}
			}
			w := httptest.NewRecorder()
			s.writeRefreshCookie(w, r, "fixture-token")
			s.expireRefreshCookie(w, r, "/")
			cookies := w.Result().Cookies()
			if len(cookies) != 3 {
				t.Fatalf("expected issue, legacy cleanup and logout cookies; got %d", len(cookies))
			}
			for _, cookie := range cookies {
				if cookie.Secure != tc.secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
					t.Fatalf("cookie attributes: Secure=%v HttpOnly=%v SameSite=%v", cookie.Secure, cookie.HttpOnly, cookie.SameSite)
				}
			}
			if cookies[0].Path != "/" || cookies[0].MaxAge != 30*24*60*60 || cookies[0].Expires.Before(time.Now().Add(29*24*time.Hour)) || cookies[1].Path != "/auth" || cookies[1].MaxAge != -1 || cookies[2].MaxAge != -1 {
				t.Fatal("cookie scope, persistence or cleanup changed")
			}
		})
	}
}

func TestRefreshCookieTLSInDevelopment(t *testing.T) {
	s := &Server{cfg: config.Config{AppEnv: "development"}}
	if !s.secureRefreshCookie(httptest.NewRequest(http.MethodPost, "https://example.test/auth/login", nil)) {
		t.Fatal("TLS cookies must be Secure in every application mode")
	}
}
