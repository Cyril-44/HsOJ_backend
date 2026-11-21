package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/storage"
)

func captchaBatchServer(t *testing.T) (*Server, string, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		r.ParseForm()
		json.NewEncoder(w).Encode(map[string]any{"success": true, "hostname": "example.com", "action": r.Form.Get("response"), "score": 0.9})
	}))
	t.Cleanup(provider.Close)
	s := New(config.Config{JWTAccessSecret: "batch-access", JWTRefreshSecret: "batch-refresh", AccessTokenTTL: time.Hour, RefreshTokenTTL: 30 * 24 * time.Hour, RecaptchaEnabled: true, RecaptchaV3SecretKey: "v3", RecaptchaVerifyURL: provider.URL, RecaptchaV3MinScore: 0.5})
	_, token := fixUser(t, s, "batch@example.com")
	return s, token, calls
}

func TestReadProofReusesVerificationAndRejectsScopeChanges(t *testing.T) {
	s, token, calls := captchaBatchServer(t)
	request := httptest.NewRequest("POST", "/auth/recaptcha/search", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-Recaptcha-Token", "search")
	w := httptest.NewRecorder()

	s.Router().ServeHTTP(w, request)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var response struct {
		Data struct {
			Proof string `json:"proof"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	getWithHostAndPeer := func(path, bearer, proof, host, remote string) int {
		r := httptest.NewRequest("GET", path, nil)
		if host != "" {
			r.Host = host
		}
		if remote != "" {
			r.RemoteAddr = remote
		}
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("X-Recaptcha-Proof", proof)
		w := httptest.NewRecorder()

		s.Router().ServeHTTP(w, r)
		return w.Code
	}
	get := func(path, bearer, proof string) int {
		return getWithHostAndPeer(path, bearer, proof, "", "")
	}
	for i := 0; i < 30; i++ {
		if got := get("/problems", token, response.Data.Proof); got != 200 {
			t.Fatal(got)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("read fan-out caused %d provider calls", calls.Load())
	}
	if got := get("/problems/missing", token, response.Data.Proof); got != 403 {
		t.Fatal("proof crossed action", got)
	}
	_, other := fixUser(t, s, "batch-other@example.com")
	if got := get("/problems", other, response.Data.Proof); got != 403 {
		t.Fatal("proof crossed account", got)
	}
	if got := get("/problems", token, response.Data.Proof+"tampered"); got != 403 {
		t.Fatal("tampered proof accepted", got)
	}
	if got := getWithHostAndPeer("/problems", token, response.Data.Proof, "other.example", ""); got != 403 {
		t.Fatal("proof crossed transport host", got)
	}
	if got := getWithHostAndPeer("/problems", token, response.Data.Proof, "", "192.0.2.99:1234"); got != 403 {
		t.Fatal("proof crossed client IP", got)
	}
	r := httptest.NewRequest("POST", "/problems", strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Recaptcha-Proof", response.Data.Proof)
	w = httptest.NewRecorder()

	s.Router().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("read proof authorized mutation", w.Code)
	}
}

func TestReadProofBindsTransportHostWhenConfiguredGoogleHostDiffers(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		json.NewEncoder(w).Encode(map[string]any{
			"success": true, "hostname": "hsoj.pages.dev",
			"action": r.Form.Get("response"), "score": 0.9,
		})
	}))
	defer provider.Close()
	s := New(config.Config{
		JWTAccessSecret: "read-proof-access", JWTRefreshSecret: "read-proof-refresh",
		AccessTokenTTL: time.Hour, RefreshTokenTTL: 30 * 24 * time.Hour,
		RecaptchaEnabled: true, RecaptchaAllowedHostnames: []string{"hsoj.pages.dev"},
		RecaptchaV3SecretKey: "v3", RecaptchaVerifyURL: provider.URL, RecaptchaV3MinScore: 0.5,
	})
	_, bearer := fixUser(t, s, "read-proof-host@example.com")

	exchange := httptest.NewRequest(http.MethodPost, "http://localhost/auth/recaptcha/search", nil)
	exchange.Header.Set("Authorization", "Bearer "+bearer)
	exchange.Header.Set("X-Recaptcha-Token", "search")
	exchangeResponse := httptest.NewRecorder()
	s.Router().ServeHTTP(exchangeResponse, exchange)
	if exchangeResponse.Code != http.StatusOK {
		t.Fatalf("proof exchange: %d %s", exchangeResponse.Code, exchangeResponse.Body.String())
	}
	var body struct {
		Data struct {
			Proof string `json:"proof"`
		} `json:"data"`
	}
	if err := json.Unmarshal(exchangeResponse.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	get := func(host, remote string) int {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/problems", nil)
		if remote != "" {
			r.RemoteAddr = remote
		}
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("X-Recaptcha-Proof", body.Data.Proof)
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, r)
		return w.Code
	}
	if got := get("localhost", ""); got != http.StatusOK {
		t.Fatalf("proof should bind the API transport host localhost: %d", got)
	}
	if got := get("hsoj.pages.dev", ""); got != http.StatusForbidden {
		t.Fatalf("proof must not replace its transport-host binding with configured Google hostname: %d", got)
	}
	if got := get("localhost", "192.0.2.99:1234"); got != http.StatusForbidden {
		t.Fatalf("proof should bind the immediate client peer: %d", got)
	}
}

func TestBatchDownloadOneVerificationAndAllOrNothingPermissions(t *testing.T) {
	s, token, calls := captchaBatchServer(t)
	id, err := s.auth.ParseAccess(token)
	if err != nil {
		t.Fatal(err)
	}
	entries := []map[string]string{}
	for i := 0; i < 30; i++ {
		f, err := s.storageService.Put(context.Background(), storage.UserData, id, "", "payload", "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, map[string]string{"name": f.ID + ".txt", "fileId": f.ID})
	}
	download := func(items []map[string]string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{"entries": items})
		r := httptest.NewRequest("POST", "/personal/files/download-batch", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Recaptcha-Token", "file_download")
		w := httptest.NewRecorder()

		s.Router().ServeHTTP(w, r)
		return w
	}
	w := download(entries)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(archive.File) != 30 || calls.Load() != 1 {
		t.Fatal("batch fan-out", len(archive.File), calls.Load())
	}
	for _, f := range archive.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(raw) != "payload" {
			t.Fatal("archive corrupted", err)
		}
	}
	foreign, err := s.storageService.Put(context.Background(), storage.UserData, uuid.New(), "", "secret", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	denied := download(append(entries, map[string]string{"name": "foreign.txt", "fileId": foreign.ID}))
	if denied.Code != 403 || strings.Contains(denied.Body.String(), "secret") {
		t.Fatal("partial unauthorized archive", denied.Code)
	}
	if got := download([]map[string]string{{"name": "../escape", "text": "x"}}); got.Code != 400 {
		t.Fatal("unsafe archive path", got.Code)
	}
	if got := download([]map[string]string{{"name": "same", "text": "x"}, {"name": "same", "text": "y"}}); got.Code != 400 {
		t.Fatal("duplicate archive path", got.Code)
	}
}
