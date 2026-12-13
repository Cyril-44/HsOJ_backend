package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

func TestWithIdempotencyLimitSpoolsLargeBodyToTempFileAndCleansUp(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	closeFixture(t, s)

	var seenBody []byte
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		seenBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read spooled body: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})

	largePayload := bytes.Repeat([]byte("A"), maxIdempotentRequestBody+4096)
	handler := s.withIdempotencyLimit(int64(len(largePayload)) + 1024)(next)

	req1 := httptest.NewRequest(http.MethodPost, "/contests/demo/batches", bytes.NewReader(largePayload))
	req1.Header.Set("Idempotency-Key", "large-upload-key")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusAccepted || !bytes.Equal(seenBody, largePayload) {
		t.Fatalf("first large idempotent request failed: status=%d len=%d", rec1.Code, len(seenBody))
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temp spool file leaked after request: entries=%d err=%v", len(entries), err)
	}

	// Same key + same payload replays cached response.
	reqReplay := httptest.NewRequest(http.MethodPost, "/contests/demo/batches", bytes.NewReader(largePayload))
	reqReplay.Header.Set("Idempotency-Key", "large-upload-key")
	recReplay := httptest.NewRecorder()
	handler.ServeHTTP(recReplay, reqReplay)
	if recReplay.Code != http.StatusAccepted || recReplay.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("replay failed: status=%d headers=%v", recReplay.Code, recReplay.Header())
	}

	// Same key + different payload of identical size is rejected as key reuse conflict.
	differentPayload := append([]byte(nil), largePayload...)
	differentPayload[len(differentPayload)-1] = 'B'
	reqConflict := httptest.NewRequest(http.MethodPost, "/contests/demo/batches", bytes.NewReader(differentPayload))
	reqConflict.Header.Set("Idempotency-Key", "large-upload-key")
	recConflict := httptest.NewRecorder()
	handler.ServeHTTP(recConflict, reqConflict)
	if recConflict.Code != http.StatusConflict || !strings.Contains(recConflict.Body.String(), "idempotency_key_reused") {
		t.Fatalf("key reuse conflict not detected: status=%d body=%s", recConflict.Code, recConflict.Body.String())
	}

	// Body exceeding limit returns 413 and still cleans up any temp file.
	tooBig := bytes.Repeat([]byte("C"), len(largePayload)+2048)
	reqBig := httptest.NewRequest(http.MethodPost, "/contests/demo/batches", bytes.NewReader(tooBig))
	reqBig.Header.Set("Idempotency-Key", "too-big-key")
	recBig := httptest.NewRecorder()
	handler.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversize body, got %d", recBig.Code)
	}
	leftovers, err := filepath.Glob(filepath.Join(tmpDir, "*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("temp files left behind: %v (err=%v)", leftovers, err)
	}
}
