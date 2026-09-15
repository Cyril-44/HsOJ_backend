package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hsoj/internal/platform/config"
)

func TestRecaptchaVersionCredentialsAndProxy(t *testing.T) {
	for _, v3 := range []bool{false, true} {
		t.Run(fmt.Sprintf("v3=%v", v3), func(t *testing.T) {
			calls := 0
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Host != "verify.invalid" {
					t.Errorf("unexpected proxy destination: %s", r.URL.Host)
				}
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				want := "v2-secret"
				if v3 {
					want = "v3-secret"
				}
				if r.Form.Get("secret") != want || r.Form.Get("response") != "token" {
					t.Errorf("wrong verification form")
				}
				fmt.Fprint(w, `{"success":true,"hostname":"example.com","action":"submission","score":0.9}`)
			}))
			defer proxy.Close()
			s := New(config.Config{RecaptchaEnabled: true, RecaptchaV2SecretKey: "v2-secret", RecaptchaV3SecretKey: "v3-secret", RecaptchaSecretKey: "legacy", RecaptchaProxy: proxy.URL, RecaptchaVerifyURL: "http://verify.invalid/siteverify", RecaptchaV3MinScore: 0.5})
			handler := s.requireRecaptcha("submission", v3)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			req := httptest.NewRequest(http.MethodPost, "http://example.com/", nil)
			req.Header.Set("X-Recaptcha-Token", "token")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != http.StatusNoContent || calls != 1 {
				t.Fatalf("verification: status=%d calls=%d body=%s", response.Code, calls, response.Body.String())
			}
		})
	}
}

func TestRecaptchaFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, proxy, reply string
		v3                 bool
		secret             string
		status             int
	}{
		{name: "missing v2 secret", status: 503},
		{name: "missing v3 secret", v3: true, status: 503},
		{name: "invalid proxy", proxy: "ftp://localhost", secret: "secret", status: 503},
		{name: "unreachable proxy", proxy: "http://127.0.0.1:0", secret: "secret", reply: `{"success":true}`, status: 503},
		{name: "failed provider", secret: "secret", reply: `{"success":false}`, status: 403},
		{name: "wrong action", v3: true, secret: "secret", reply: `{"success":true,"action":"wrong","score":0.9}`, status: 403},
		{name: "low score", v3: true, secret: "secret", reply: `{"success":true,"action":"submission","score":0.1}`, status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tc.reply) }))
			defer provider.Close()
			cfg := config.Config{RecaptchaEnabled: true, RecaptchaProxy: tc.proxy, RecaptchaVerifyURL: provider.URL, RecaptchaV3MinScore: 0.5}
			if tc.v3 {
				cfg.RecaptchaV3SecretKey = tc.secret
				cfg.RecaptchaV2SecretKey = "other-version"
			} else {
				cfg.RecaptchaV2SecretKey = tc.secret
				cfg.RecaptchaV3SecretKey = "other-version"
			}
			s := New(cfg)
			handler := s.requireRecaptcha("submission", tc.v3)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("protected handler executed") }))
			req := httptest.NewRequest(http.MethodPost, "http://example.com/", strings.NewReader("{}"))
			req.Header.Set("X-Recaptcha-Token", "token")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != tc.status {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestRecaptchaEmptyProxyConnectsDirectly(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:0")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:0")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"success":true}`) }))
	defer provider.Close()
	s := New(config.Config{RecaptchaEnabled: true, RecaptchaV2SecretKey: "secret", RecaptchaVerifyURL: provider.URL})
	handler := s.requireRecaptcha("auth", false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	req := httptest.NewRequest(http.MethodPost, "http://example.com/", nil)
	req.Header.Set("X-Recaptcha-Token", "token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusNoContent {
		t.Fatalf("direct verification: %d %s", response.Code, response.Body.String())
	}
}
