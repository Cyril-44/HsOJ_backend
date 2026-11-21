package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hsoj/internal/platform/config"
	"hsoj/internal/storage"
	teamModel "hsoj/internal/team"
)

func verifyHandler(s *Server, action string, v3 bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.RecaptchaEnabled && !s.verifyRecaptcha(w, r, action, v3) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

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
			s := New(config.Config{RecaptchaEnabled: true, RecaptchaV2SecretKey: "v2-secret", RecaptchaV3SecretKey: "v3-secret", RecaptchaProxy: proxy.URL, RecaptchaVerifyURL: "http://verify.invalid/siteverify", RecaptchaV3MinScore: 0.5})
			handler := verifyHandler(s, "submission", v3, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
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
		{name: "missing hostname", secret: "secret", reply: `{"success":true}`, status: 403},
		{name: "wrong action", v3: true, secret: "secret", reply: `{"success":true,"hostname":"example.com","action":"wrong","score":0.9}`, status: 403},
		{name: "low score", v3: true, secret: "secret", reply: `{"success":true,"hostname":"example.com","action":"submission","score":0.1}`, status: 403},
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
			handler := verifyHandler(s, "submission", tc.v3, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("protected handler executed") }))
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
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"success":true,"hostname":"example.com"}`)
	}))
	defer provider.Close()
	s := New(config.Config{RecaptchaEnabled: true, RecaptchaV2SecretKey: "secret", RecaptchaVerifyURL: provider.URL})
	handler := verifyHandler(s, "auth", false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	req := httptest.NewRequest(http.MethodPost, "http://example.com/", nil)
	req.Header.Set("X-Recaptcha-Token", "token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusNoContent {
		t.Fatalf("direct verification: %d %s", response.Code, response.Body.String())
	}
}

func TestRecaptchaConfiguredExactHostnamesV2AndV3(t *testing.T) {
	for _, tc := range []struct {
		name, requestHost, providerHost string
		v3                              bool
		want                            int
	}{
		{name: "v2 uses configured browser host through internal API host", requestHost: "localhost", providerHost: "hsoj.pages.dev"},
		{name: "v3 uses configured browser host through internal API host", requestHost: "localhost", providerHost: "HSOJ.PAGES.DEV.", v3: true},
		{name: "allowed local IP literal", requestHost: "192.168.0.115:81", providerHost: "192.168.0.115"},
		{name: "unlisted host rejected despite matching request host and forged headers", requestHost: "evil.example", providerHost: "evil.example", want: http.StatusForbidden},
		{name: "provider port rejected", requestHost: "hsoj.pages.dev", providerHost: "hsoj.pages.dev:443", want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true, "hostname": tc.providerHost,
					"action": "submission", "score": 0.9,
				})
			}))
			defer provider.Close()
			s := New(config.Config{
				RecaptchaEnabled: true, RecaptchaAllowedHostnames: []string{" HSOJ.Pages.Dev. ", "192.168.0.115"},
				RecaptchaV2SecretKey: "v2", RecaptchaV3SecretKey: "v3",
				RecaptchaVerifyURL: provider.URL, RecaptchaV3MinScore: 0.5,
			})
			handler := verifyHandler(s, "submission", tc.v3, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodPost, "http://"+tc.requestHost+"/", nil)
			req.Header.Set("X-Recaptcha-Token", "token")
			if tc.name == "unlisted host rejected despite matching request host and forged headers" {
				req.Header.Set("X-Forwarded-Host", "hsoj.pages.dev")
				req.Header.Set("Origin", "https://hsoj.pages.dev")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			want := tc.want
			if want == 0 {
				want = http.StatusNoContent
			}
			if response.Code != want {
				t.Fatalf("verification status=%d, want=%d body=%s", response.Code, want, response.Body.String())
			}
		})
	}
}

func TestRecaptchaWithoutAllowlistRequiresExactRequestHostname(t *testing.T) {
	for _, tc := range []struct {
		name, providerReply string
		want                int
	}{
		{name: "same hostname", providerReply: `{"success":true,"hostname":"example.com"}`, want: http.StatusNoContent},
		{name: "different hostname", providerReply: `{"success":true,"hostname":"other.example"}`, want: http.StatusForbidden},
		{name: "missing hostname", providerReply: `{"success":true}`, want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tc.providerReply) }))
			defer provider.Close()
			s := New(config.Config{RecaptchaEnabled: true, RecaptchaV2SecretKey: "v2", RecaptchaVerifyURL: provider.URL})
			handler := verifyHandler(s, "auth", false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodPost, "http://example.com/", nil)
			req.Header.Set("X-Recaptcha-Token", "token")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != tc.want {
				t.Fatalf("verification status=%d, want=%d body=%s", response.Code, tc.want, response.Body.String())
			}
		})
	}
}

// Session endpoints are CAPTCHA-exempt: the refresh rotation runs in the
// background after the 15-minute access-token TTL and must never surface an
// interactive checkbox; logout is a harmless cookie clear.
func TestSessionEndpointsCaptchaxExempt(t *testing.T) {
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("session management must not verify any captcha")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
	}))
	defer verifier.Close()
	s := New(config.Config{
		JWTAccessSecret: "a", JWTRefreshSecret: "r", AccessTokenTTL: time.Hour, RefreshTokenTTL: time.Hour,
		RecaptchaEnabled: true, RecaptchaV2SecretKey: "v2-secret", RecaptchaV3SecretKey: "v3-secret",
		RecaptchaVerifyURL: verifier.URL,
	})
	user, _, err := s.auth.Register("session-exempt@hsoj.local", "password1234", "Exempt")
	if err != nil {
		t.Fatal(err)
	}
	refresh := s.auth.NewRefreshToken(user)

	// Refresh without any captcha token rotates the cookie (single use).
	req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
	req.AddCookie(&http.Cookie{Name: "refresh_token", Value: refresh})
	rec := httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("captcha-free refresh: %d %s", rec.Code, rec.Body.String())
	}
	// The rotated token replays to 200 within the grace window (a lost
	// refresh response must not strand the session) and dies after it.
	req = httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
	req.AddCookie(&http.Cookie{Name: "refresh_token", Value: refresh})
	rec = httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("grace-window replay must succeed: %d %s", rec.Code, rec.Body.String())
	}

	// Logout without any captcha token.
	req = httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	rec = httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "loggedOut") {
		t.Fatalf("captcha-free logout: %d %s", rec.Code, rec.Body.String())
	}

	// Register/login still require the interactive captcha.
	req = httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"session-exempt@hsoj.local","password":"password1234"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "recaptcha_required") {
		t.Fatalf("login must keep the v2 captcha: %d %s", rec.Code, rec.Body.String())
	}
}

// Team profile and admin user reads use their operation-specific v3 actions.
// Generic raw downloads exempt asset records after category authorization.
func TestRecaptchaPolicyAlignment(t *testing.T) {
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Form.Get("secret") != "v3-secret" {
			t.Errorf("policy %s must select the v3 secret", r.Form.Get("response"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "hostname": "example.com", "score": 0.9, "action": r.Form.Get("response")})
	}))
	defer verifier.Close()
	s := New(config.Config{
		JWTAccessSecret: "a", JWTRefreshSecret: "r", AccessTokenTTL: time.Hour, RefreshTokenTTL: time.Hour,
		RecaptchaEnabled: true, RecaptchaV3SecretKey: "v3-secret",
		RecaptchaVerifyURL: verifier.URL, RecaptchaV3MinScore: 0.5,
	})
	sinkBootstrapAdmin(t, s)
	teamOwnerID, teamOwnerToken := fixUser(t, s, "policy-owner@hsoj.local")
	team, err := s.teamService.CreateTeam(teamOwnerID, teamModel.TeamInput{Name: "PolicyTeam", JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}

	// PATCH /teams/{teamId}/profile with a v3 token passes.
	patch := httptest.NewRequest(http.MethodPatch, "/teams/"+team.ID.String()+"/profile", strings.NewReader(`{"description":"v3 aligned","reason":"profile update"}`))
	patch.Header.Set("Authorization", "Bearer "+teamOwnerToken)
	patch.Header.Set("X-Recaptcha-Token", "team_admin")
	patchRec := httptest.NewRecorder()

	s.Router().ServeHTTP(patchRec, patch)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("domain profile with v3 token: %d %s", patchRec.Code, patchRec.Body.String())
	}

	// /admin/users carries the admin v3 policy; the pre-issued token stays
	// valid after the role assignment (ParseAccess verifies signatures).
	adminID, adminToken := fixUser(t, s, "policy-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/users", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	req.Header.Set("X-Recaptcha-Token", "search")
	rec := httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin users with v3 token: %d %s", rec.Code, rec.Body.String())
	}
	// Without the token it must fail closed.
	bare := httptest.NewRequest(http.MethodGet, "/admin/users", nil)
	bare.Header.Set("Authorization", "Bearer "+adminToken)
	bareRec := httptest.NewRecorder()

	s.Router().ServeHTTP(bareRec, bare)
	if bareRec.Code != http.StatusForbidden || !strings.Contains(bareRec.Body.String(), "recaptcha_required") {
		t.Fatalf("admin without token must fail closed: %d", bareRec.Code)
	}

	// Raw downloads follow router-level reusable file_read policy uniformly across categories.
	owner, fileOwnerToken := fixUser(t, s, "policy-file-owner@hsoj.local")
	record, err := s.storageService.Put(context.Background(), storage.Assets, owner, "", "asset bytes", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	rawBare := httptest.NewRequest(http.MethodGet, "/personal/files/"+record.ID+"/raw", nil)
	rawBare.Header.Set("Authorization", "Bearer "+fileOwnerToken)
	rawBareRec := httptest.NewRecorder()
	s.Router().ServeHTTP(rawBareRec, rawBare)
	if rawBareRec.Code != http.StatusForbidden || !strings.Contains(rawBareRec.Body.String(), "recaptcha_required") {
		t.Fatalf("asset raw without captcha should follow route policy: %d %s", rawBareRec.Code, rawBareRec.Body.String())
	}
	raw := httptest.NewRequest(http.MethodGet, "/personal/files/"+record.ID+"/raw", nil)
	raw.Header.Set("Authorization", "Bearer "+fileOwnerToken)
	raw.Header.Set("X-Recaptcha-Token", "file_read")
	rawRec := httptest.NewRecorder()
	s.Router().ServeHTTP(rawRec, raw)
	if rawRec.Code != http.StatusOK || rawRec.Body.String() != "asset bytes" {
		t.Fatalf("asset raw read with file_read token: %d %s", rawRec.Code, rawRec.Body.String())
	}
}

// Wrong credentials on login / email change / password change return the
// dedicated invalid_credentials code (distinct from session-expiry
// unauthorized) with the offending field in details.
func TestInvalidCredentialsErrorCode(t *testing.T) {
	s := fixServer(t)
	user, _, err := s.auth.Register("cred-user@hsoj.local", "password1234", "Cred")
	if err != nil {
		t.Fatal(err)
	}
	_, token := fixUser(t, s, "cred-other@hsoj.local")

	// Login with a wrong password.
	record := doJSON(t, s, http.MethodPost, "/auth/login", "",
		`{"email":"cred-user@hsoj.local","password":"wrong-password"}`)
	if record.Code != http.StatusUnauthorized || !strings.Contains(record.Body.String(), `"code":"invalid_credentials"`) {
		t.Fatalf("login: %d %s", record.Code, record.Body.String())
	}
	if !strings.Contains(record.Body.String(), `"field":"password"`) {
		t.Fatalf("login details: %s", record.Body.String())
	}
	// Unknown email is the same code (no account enumeration).
	record = doJSON(t, s, http.MethodPost, "/auth/login", "",
		`{"email":"nobody@hsoj.local","password":"wrong-password"}`)
	if record.Code != http.StatusUnauthorized || !strings.Contains(record.Body.String(), `"code":"invalid_credentials"`) {
		t.Fatalf("unknown email: %d %s", record.Code, record.Body.String())
	}

	// currentPassword wrong on email change.
	record = doJSON(t, s, http.MethodPatch, "/auth/email", token,
		`{"currentPassword":"wrong-password","newEmail":"cred-new@hsoj.local"}`)
	if record.Code != http.StatusUnauthorized || !strings.Contains(record.Body.String(), `"code":"invalid_credentials"`) ||
		!strings.Contains(record.Body.String(), `"field":"password"`) {
		t.Fatalf("email change: %d %s", record.Code, record.Body.String())
	}

	// currentPassword wrong on password change.
	record = doJSON(t, s, http.MethodPatch, "/auth/password", token,
		`{"currentPassword":"wrong-password","newPassword":"password56789012"}`)
	if record.Code != http.StatusUnauthorized || !strings.Contains(record.Body.String(), `"code":"invalid_credentials"`) ||
		!strings.Contains(record.Body.String(), `"field":"password"`) {
		t.Fatalf("password change: %d %s", record.Code, record.Body.String())
	}

	// Session-expiry unauthorized keeps the generic code (refresh without
	// a valid cookie).
	record = doJSON(t, s, http.MethodPost, "/auth/refresh", "", `{}`)
	if record.Code != http.StatusUnauthorized || strings.Contains(record.Body.String(), "invalid_credentials") {
		t.Fatalf("refresh must stay generic unauthorized: %d %s", record.Code, record.Body.String())
	}
	_ = user
}

// TestRecaptchaVerifyTransportRetry: one flaky round trip to the siteverify
// endpoint must be retried silently instead of surfacing 503.
func TestRecaptchaVerifyTransportRetry(t *testing.T) {
	var calls int32
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			// 第一跳：直接断开连接模拟出网抖动。
			hj, ok := w.(http.Hijacker)
			if ok {
				conn, _, _ := hj.Hijack()
				_ = conn.Close()
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "hostname": "example.com"})
	}))
	defer verifier.Close()
	s := New(config.Config{
		JWTAccessSecret: "a", JWTRefreshSecret: "r", AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour,
		RecaptchaEnabled: true, RecaptchaV2SecretKey: "k", RecaptchaV3SecretKey: "k3",
		RecaptchaVerifyURL: verifier.URL, RecaptchaV3MinScore: 0.5,
	})
	userID, token, err := s.auth.Register("retry-probe@hsoj.local", "password1234", "Retry")
	if err != nil {
		t.Fatal(err)
	}
	_ = userID
	req := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"retry-probe@hsoj.local","password":"password1234"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Recaptcha-Token", "tok")
	rec := httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("verify retry path: %d %s", rec.Code, rec.Body.String())
	}
	if atomic.LoadInt32(&calls) < 2 {
		t.Fatalf("expected retry after transport error, calls=%d", calls)
	}
}
