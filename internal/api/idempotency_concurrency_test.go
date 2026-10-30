package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIdempotencyInProgressDoesNotUnlockTwice(t *testing.T) {
	s := fixServer(t)
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	defer func() { close(release); <-done }()
	h := s.withIdempotency(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Idempotency-Key") == "blocked" {
			close(entered)
			<-release
		}
		w.WriteHeader(201)
	}))
	call := func(key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/local-fixture", strings.NewReader(`{}`))
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	go func() { defer close(done); call("blocked") }()
	<-entered
	if w := call("blocked"); w.Code != 409 || !strings.Contains(w.Body.String(), "idempotency_in_progress") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := call("independent"); w.Code != 201 {
		t.Fatal("unrelated key blocked", w.Code)
	}
}
