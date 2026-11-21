package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCanceledUploadQueueWaitReturnsUncachedServiceUnavailable(t *testing.T) {
	s := fixServer(t)
	_, token := fixUser(t, s, "queue-cancel@upload.local")
	owner, _ := s.auth.ParseAccess(token)
	key := "drive:" + owner.String()
	releaseActive, err := s.uploadQueue.acquire(context.Background(), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseActive()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/personal/drive/entries", strings.NewReader(`{"expectedRevision":0,"files":[{"name":"queued.txt","content":"bytes"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Idempotency-Key", "queue-cancel-once")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { s.Router().ServeHTTP(response, request); close(done) }()

	deadline := time.Now().Add(2 * time.Second)
	queued := false
	for time.Now().Before(deadline) {
		s.uploadQueue.mu.Lock()
		lock := s.uploadQueue.locks[key]
		queued = lock != nil && len(lock.waiters) == 1
		s.uploadQueue.mu.Unlock()
		if queued {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !queued {
		cancel()
		t.Fatal("upload never reached the destination queue")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled queued upload did not return")
	}
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"code":"upload_queue_canceled"`) {
		t.Fatalf("canceled queue response: %d %s", response.Code, response.Body.String())
	}
	s.idempotency.mu.Lock()
	_, cached := s.idempotency.entries["queue-cancel-once"]
	s.idempotency.mu.Unlock()
	if cached {
		t.Fatal("transient cancellation response was cached for idempotency replay")
	}
}

func TestProblemLinkImportIdempotentReplayKeepsRevisionHeaders(t *testing.T) {
	const link = "https://file.io/once"
	stub := &importStub{responses: map[string]stubResponse{link: {status: http.StatusOK, body: "link bytes"}}}
	s, token := importFixture(t, stub, false)
	owner, err := s.auth.ParseAccess(token)
	if err != nil {
		t.Fatal(err)
	}
	mustCreateProblem(t, s, owner, "link-replay", uuid.Nil, false, false)
	editor, err := s.problemService.Editor(owner, "link-replay")
	if err != nil {
		t.Fatal(err)
	}
	operationID := uuid.NewString()
	body := `{"url":"` + link + `","name":"link.in","operationId":"` + operationID + `"}`
	call := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/problems/link-replay/files/import", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Match", strconv.Itoa(editor.Version))
		r.Header.Set("Idempotency-Key", "link-import-once")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, r)
		return w
	}
	first := call()
	replay := call()
	if first.Code != http.StatusCreated || replay.Code != http.StatusCreated {
		t.Fatalf("import/replay: first=%d %s replay=%d %s", first.Code, first.Body.String(), replay.Code, replay.Body.String())
	}
	for _, name := range []string{"X-HsOJ-Revision", "X-HsOJ-Base-Revision"} {
		if first.Header().Get(name) == "" || replay.Header().Get(name) != first.Header().Get(name) {
			t.Fatalf("revision header %s missing or changed: first=%q replay=%q", name, first.Header().Get(name), replay.Header().Get(name))
		}
	}
	if replay.Header().Get("X-Idempotent-Replay") != "true" || len(stub.calls) != 1 {
		t.Fatalf("expected cached replay without another fetch: replay=%v fetches=%d", replay.Header(), len(stub.calls))
	}
}
