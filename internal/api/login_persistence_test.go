package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

func loginPersistenceServer() *Server {
	return New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: 30 * 24 * time.Hour, JWTAccessSecret: "access", JWTRefreshSecret: "refresh"})
}

func refreshCookieRequest(s *Server, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()

	s.Router().ServeHTTP(w, r)
	return w
}

func TestPersistentRefreshCookieThroughAPIProxy(t *testing.T) {
	s := loginPersistenceServer()
	closeFixture(t, s)
	s.cfg.AppEnv = "production"
	router := s.Router()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/api")
		router.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	r, err := client.Post(proxy.URL+"/api/auth/register", "application/json", strings.NewReader(`{"email":"cookie@example.com","password":"password1234","displayName":"Cookie"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, r.Body)
	r.Body.Close()
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d", r.StatusCode)
	}
	cookie := r.Cookies()[0]
	if cookie.Path != "/" || cookie.MaxAge != 30*24*60*60 || !cookie.HttpOnly || cookie.Secure || cookie.Expires.Before(time.Now().Add(29*24*time.Hour)) {
		t.Fatal("production HTTP cookie must persist for 30 days across proxy paths")
	}
	// cookiejar enforces browser Path rules, unlike Request.AddCookie.
	r, err = client.Post(proxy.URL+"/api/auth/refresh", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(r.Body)
		t.Fatalf("proxy refresh: %d %s", r.StatusCode, body)
	}
	io.Copy(io.Discard, r.Body)
	r.Body.Close()
	for _, path := range []string{"login", "refresh", "refresh", "logout"} {
		body := ""
		if path == "login" {
			body = `{"email":"cookie@example.com","password":"password1234"}`
		}
		r, err = client.Post(proxy.URL+"/api/auth/"+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("production HTTP %s failed: %d", path, r.StatusCode)
		}
	}
	r, err = client.Post(proxy.URL+"/api/auth/refresh", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatal("logout must remove the browser cookie")
	}
}

func TestRefreshRetriesUseTheSameCookieAndLogoutRevokesIt(t *testing.T) {
	s := loginPersistenceServer()
	u, _, _ := s.auth.Register("retry@example.com", "password1234", "Retry")
	old := &http.Cookie{Name: "refresh_token", Value: s.auth.NewRefreshToken(u)}
	const count = 6
	responses := make([]*httptest.ResponseRecorder, count)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func(i int) { defer wg.Done(); responses[i] = refreshCookieRequest(s, old) }(i)
	}
	wg.Wait()
	var replacement *http.Cookie
	for _, response := range responses {
		if response.Code != http.StatusOK {
			t.Fatalf("concurrent refresh: %d %s", response.Code, response.Body.String())
		}
		cookie := response.Result().Cookies()[0]
		if replacement != nil && cookie.Value != replacement.Value {
			t.Fatal("grace retry minted a different browser cookie")
		}
		replacement = cookie
	}
	r := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	r.AddCookie(old) // Lost refresh response: browser still has the old token.
	w := httptest.NewRecorder()

	s.Router().ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Result().Cookies()[0].MaxAge != -1 {
		t.Fatal("logout must expire the browser cookie")
	}
	for _, cookie := range []*http.Cookie{old, replacement} {
		if response := refreshCookieRequest(s, cookie); response.Code != http.StatusUnauthorized {
			t.Fatal("logout left a rotation token usable")
		}
	}
}

func TestLoginSettingsHistoryAndSessionSurviveRestart(t *testing.T) {
	s := loginPersistenceServer()
	admin, access, _ := s.auth.Register("settings@example.com", "password1234", "Admin")
	_, plain := fixUser(t, s, "plain-settings@example.com")
	initial := s.auth.LoginSettings()
	if initial.PersistenceDays != 30 {
		t.Fatal("default persistence must be 30 days")
	}
	for _, path := range []string{"/admin/auth/settings", "/admin/auth/settings/revisions"} {
		if record := doJSON(t, s, http.MethodGet, path, plain, ""); record.Code != http.StatusForbidden {
			t.Fatal("plain user accessed login settings")
		}
	}
	for _, body := range []string{`{"persistenceDays":0,"reason":"invalid"}`, `{"persistenceDays":3651,"reason":"invalid"}`, `{"persistenceDays":1.5,"reason":"invalid"}`, `{"persistenceDays":7,"reason":""}`} {
		if record := doJSON(t, s, http.MethodPatch, "/admin/auth/settings", access, body); record.Code != http.StatusBadRequest {
			t.Fatalf("invalid settings accepted: %s", body)
		}
	}
	w := doJSON(t, s, http.MethodPatch, "/admin/auth/settings", access, `{"persistenceDays":7,"registrationEnabled":true,"expectedRevision":1,"reason":"shorter lifetime"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("settings update: %d %s", w.Code, w.Body.String())
	}
	refresh := &http.Cookie{Name: "refresh_token", Value: s.auth.NewRefreshToken(admin)}
	w = refreshCookieRequest(s, refresh)
	if w.Code != http.StatusOK || w.Result().Cookies()[0].MaxAge != 7*24*60*60 {
		t.Fatal("cookie lifetime did not follow administrator settings")
	}
	refresh = w.Result().Cookies()[0]
	restarted := s // SQL restart coverage lives in ci/integration/sessions_test.go.
	w = doJSON(t, restarted, http.MethodPost, "/admin/auth/settings/revisions/"+initial.ID.String()+"/restore", access, `{"expectedRevision":2,"reason":"restore defaults"}`)
	if w.Code != http.StatusOK || restarted.auth.LoginSettings().PersistenceDays != 30 {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	history := restarted.auth.LoginSettingsHistory()
	if len(history) != 3 || history[0].RevisionNo != 3 || history[1].PersistenceDays != 7 {
		t.Fatal("restore rewrote settings history")
	}
	w = doJSON(t, restarted, http.MethodGet, "/admin/logs?sources=admin", access, "")
	var envelope struct {
		Data struct {
			Items []struct {
				Action   string `json:"action"`
				TargetID string `json:"targetId"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Data.Items) != 2 ||
		envelope.Data.Items[0].Action != "login_settings_restore" || envelope.Data.Items[0].TargetID == "" ||
		envelope.Data.Items[1].Action != "login_settings_update" || envelope.Data.Items[1].TargetID == "" {
		t.Fatalf("audit history lost across restart: %s", w.Body.String())
	}
}
