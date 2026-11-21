package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/api"
	"hsoj/internal/auth"
	"hsoj/internal/platform/config"
	"hsoj/internal/store"
)

func TestSQLHTTPLoginCookieAndSettingsAcrossRestart(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.sh")
	}
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`))
			return
		}
		w.WriteHeader(200)
	}))
	defer objects.Close()
	cfg := config.Config{DatabaseURL: os.Getenv("LIVE_DATABASE_URL"), MinIOEndpoint: strings.TrimPrefix(objects.URL, "http://"), MinIOAccessKey: "fixture", MinIOSecretKey: "fixture", MinIOBucket: "fixture", JWTAccessSecret: "http-a", JWTRefreshSecret: "http-r", AccessTokenTTL: time.Minute, RefreshTokenTTL: 30 * 24 * time.Hour}
	first, err := api.NewWithError(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	endpoint := httptest.NewServer(http.StripPrefix("/api", first.Router()))
	defer endpoint.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	request := func(method, path string, payload any, access string) map[string]json.RawMessage {
		raw, _ := json.Marshal(payload)
		req, err := http.NewRequest(method, endpoint.URL+"/api"+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var result map[string]json.RawMessage
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode/100 != 2 {
			t.Fatalf("%s %s: %d %s", method, path, response.StatusCode, result["error"])
		}
		return result
	}
	result := request("POST", "/auth/register", map[string]any{"email": uuid.NewString() + "@example.com", "password": "password1234", "displayName": "HTTP owner"}, "")
	var registered struct {
		User        auth.User `json:"user"`
		AccessToken string    `json:"accessToken"`
	}
	if err := json.Unmarshal(result["data"], &registered); err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(endpoint.URL + "/api/auth/refresh")
	if len(jar.Cookies(parsed)) != 1 {
		t.Fatal("refresh cookie unavailable at proxy path")
	}
	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New(cfg.JWTAccessSecret, cfg.JWTRefreshSecret, time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	if err := accounts.SetRole(registered.User.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	request("PATCH", "/admin/auth/settings", map[string]any{"expectedRevision": accounts.LoginSettings().RevisionNo, "registrationEnabled": true, "persistenceDays": 7, "reason": "HTTP configuration"}, registered.AccessToken)
	// A newly constructed API reads the same account/session/settings rows.
	second, err := api.NewWithError(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	var settingsRows int
	if err := db.DB.QueryRow(`SELECT count(*) FROM auth.login_settings`).Scan(&settingsRows); err != nil {
		t.Fatal(err)
	}
	if settingsRows != 1 {
		t.Fatalf("login settings rows after API restart=%d, want one", settingsRows)
	}
	restart := httptest.NewServer(http.StripPrefix("/api", second.Router()))
	defer restart.Close()
	endpoint = restart
	refreshed := request("POST", "/auth/refresh", map[string]any{}, "")
	if len(refreshed["data"]) == 0 {
		t.Fatal("refresh lost after restart")
	}
	if accounts.RefreshTTL() != 7*24*time.Hour {
		t.Fatal("HTTP setting did not persist")
	}
	if _, err := accounts.UpdateLoginSettings(registered.User.ID, auth.LoginSettingsInput{ExpectedRevision: accounts.LoginSettings().RevisionNo, PersistenceDays: 30, RegistrationEnabled: true, Reason: "restore HTTP test default"}); err != nil {
		t.Fatal(err)
	}
}
