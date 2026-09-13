package api

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"hsoj/internal/platform/config"
	"hsoj/internal/store"
)

// TestSettingsSurviveRestart proves website settings (root-domain homepage
// intro) persist across a full restart when DATABASE_URL is configured.
func TestSettingsSurviveRestart(t *testing.T) {
	databaseURL := os.Getenv("LIVE_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("LIVE_DATABASE_URL not set")
	}
	cfg := config.Config{
		AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour,
		JWTAccessSecret: "a", JWTRefreshSecret: "r", DatabaseURL: databaseURL,
	}
	if st, err := openStoreForTest(databaseURL); err == nil {
		_, _ = st.DB.Exec("DELETE FROM store.service_state")
	}
	first := New(cfg)
	email := "proof-" + time.Now().Format("150405.000000000") + "@hsoj.local"
	// Register (first user → admin) then set the root homepage intro.
	record := doJSON(t, first, http.MethodPost, "/auth/register", "",
		`{"email":"`+email+`","password":"password1234","displayName":"Root"}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", record.Code, record.Body.String())
	}
	token := loginForProof(t, first, email)
	record = doJSON(t, first, http.MethodPatch, "/domains/0/profile", token,
		`{"description":"# 欢迎使用 HsOJ\n全站公告：每周三模拟赛。","reason":"init homepage"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("patch root profile: %d %s", record.Code, record.Body.String())
	}
	// Full restart: fresh server over the same database.
	restarted := New(cfg)
	record = doJSON(t, restarted, http.MethodGet, "/domains/0", "", "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "每周三模拟赛") {
		t.Fatalf("root intro did NOT survive restart: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, restarted, http.MethodPost, "/auth/login", "",
		`{"email":"`+email+`","password":"password1234"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"role":"admin"`) {
		t.Fatalf("account did not survive restart: %d %s", record.Code, record.Body.String())
	}
}

func openStoreForTest(databaseURL string) (*store.Store, error) { return store.Open(databaseURL) }

func loginForProof(t *testing.T, s *Server, email string) string {
	t.Helper()
	record := doJSON(t, s, http.MethodPost, "/auth/login", "",
		`{"email":"`+email+`","password":"password1234"}`)
	var response struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.String()), &response); err != nil || response.Data.AccessToken == "" {
		t.Fatalf("login: %d %s", record.Code, record.Body.String())
	}
	return response.Data.AccessToken
}
