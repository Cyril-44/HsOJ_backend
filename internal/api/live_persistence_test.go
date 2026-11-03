package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

// TestLivePersistence runs only when LIVE_DATABASE_URL is set: full
// PostgreSQL table + MinIO object store round-trip across a restart.
func TestLivePersistence(t *testing.T) {
	databaseURL := os.Getenv("LIVE_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("LIVE_DATABASE_URL not set")
	}
	cfg := config.Config{
		AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour,
		JWTAccessSecret: "a", JWTRefreshSecret: "r",
		DatabaseURL:   databaseURL,
		MinIOEndpoint: os.Getenv("LIVE_MINIO_ENDPOINT"), MinIOAccessKey: os.Getenv("LIVE_MINIO_ACCESS"),
		MinIOSecretKey: os.Getenv("LIVE_MINIO_SECRET"), MinIOBucket: "hsoj-files",
	}
	first := New(cfg)
	email := "live-" + time.Now().Format("150405.000000000") + "@hsoj.local"
	request := httptest.NewRequest(http.MethodPost, "/auth/register",
		strings.NewReader(`{"email":"`+email+`","password":"password1234","displayName":"Live"}`))
	record := httptest.NewRecorder()

	first.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", record.Code, record.Body.String())
	}
	// Restart: a fresh server over the same database + MinIO.
	restarted := New(cfg)
	request = httptest.NewRequest(http.MethodPost, "/auth/login",
		strings.NewReader(`{"email":"`+email+`","password":"password1234"}`))
	record = httptest.NewRecorder()

	restarted.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("login after restart: %d %s", record.Code, record.Body.String())
	}
	if !strings.Contains(record.Body.String(), `"role":"admin"`) {
		t.Fatalf("first-user admin role did not survive the restart: %s", record.Body.String())
	}
}

// TestLiveDriveUpload exercises a real MinIO upload/download through the
// drive API (gated like TestLivePersistence).
func TestLiveDriveUpload(t *testing.T) {
	databaseURL := os.Getenv("LIVE_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("LIVE_DATABASE_URL not set")
	}
	if os.Getenv("LIVE_MINIO_ENDPOINT") == "" {
		t.Skip("LIVE_MINIO_ENDPOINT not set")
	}
	cfg := config.Config{
		AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour,
		JWTAccessSecret: "a", JWTRefreshSecret: "r",
		DatabaseURL:   databaseURL,
		MinIOEndpoint: os.Getenv("LIVE_MINIO_ENDPOINT"), MinIOAccessKey: os.Getenv("LIVE_MINIO_ACCESS"),
		MinIOSecretKey: os.Getenv("LIVE_MINIO_SECRET"), MinIOBucket: "hsoj-files",
	}
	s := New(cfg)
	sinkBootstrapAdmin(t, s)
	_, token := fixUser(t, s, "live-drive-"+time.Now().Format("150405")+"@hsoj.local")
	record := doJSON(t, s, http.MethodPost, "/drives/me/entries", token,
		`{"expectedRevision":0,"files":[{"name":"live.md","contentType":"text/markdown","content":"# stored in MinIO"}]}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("drive upload: %d %s", record.Code, record.Body.String())
	}
	var node struct {
		Data struct {
			Revision int64 `json:"revision"`
			Items    []struct {
				ID     string `json:"id"`
				FileID string `json:"fileId"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := jsonUnmarshalHelper(record.Body.String(), &node); err != nil {
		t.Fatal(err)
	}
	if node.Data.Revision != 1 || len(node.Data.Items) != 1 {
		t.Fatalf("drive upload result: %s", record.Body.String())
	}
	fileID := node.Data.Items[0].FileID
	// MinIO objects are served only through the authenticated generic file API.
	record = doJSON(t, s, http.MethodGet, "/files/"+fileID+"/download-url", token, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "/files/"+fileID+"/raw") {
		t.Fatalf("authenticated backend URL expected: %d %s", record.Code, record.Body.String())
	}
	// Prove this is durable object storage: a new API instance must fetch bytes.
	restarted, err := NewWithError(cfg)
	if err != nil {
		t.Fatal(err)
	}
	record = doJSON(t, restarted, http.MethodGet, "/files/"+fileID+"/raw", token, "")
	if record.Code != http.StatusOK || record.Body.String() != "# stored in MinIO" {
		t.Fatalf("MinIO bytes after API restart: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, restarted, http.MethodGet, "/files/"+fileID+"/raw", "", "")
	if record.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous raw download: %d", record.Code)
	}
}

func jsonUnmarshalHelper(raw string, v any) error { return json.Unmarshal([]byte(raw), v) }
