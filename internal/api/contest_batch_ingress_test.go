package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/auth"
	"hsoj/internal/platform/config"
)

func TestContestBatchIngressReportsOriginBytesBeforeRequestCompletes(t *testing.T) {
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server required for ingress progress regression")
	}
	root, err := os.MkdirTemp("", "hsoj-batch-ingress-redis-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "redis.sock")
	command := exec.Command(binary, "--port", "0", "--unixsocket", socket, "--save", "", "--appendonly", "no")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	}()

	redisClient := redis.NewClient(&redis.Options{Network: "unix", Addr: socket})
	defer redisClient.Close()
	readyCtx, readyCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer readyCancel()
	for {
		if err := redisClient.Ping(readyCtx).Err(); err == nil {
			break
		}
		select {
		case <-readyCtx.Done():
			t.Fatalf("redis did not become ready: %v", readyCtx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}

	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	closeFixture(t, s)
	s.redis = redisClient
	s.uploadQueue = uploadQueue{}
	actorID, uploadID := uuid.New(), uuid.New()
	channel := "hsoj:upload:" + actorID.String() + ":" + uploadID.String()
	progressCtx, progressCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer progressCancel()
	pubsub := redisClient.Subscribe(progressCtx, channel)
	defer pubsub.Close()
	if _, err := pubsub.Receive(progressCtx); err != nil {
		t.Fatalf("subscribe to upload progress: %v", err)
	}
	progress := pubsub.Channel()

	prefix := "{\"archive\":\"prefix-"
	suffix := strings.Repeat("payload-", 40) + "-suffix\"}"
	wantBody := prefix + suffix
	reader, writer := io.Pipe()
	defer writer.CloseWithError(io.ErrClosedPipe)
	requestCtx := auth.WithUser(context.Background(), auth.User{ID: actorID})
	request := httptest.NewRequest(http.MethodPost, "/contests/"+uuid.NewString()+"/batches?uploadId="+uploadID.String(), reader).WithContext(requestCtx)
	request.ContentLength = int64(len(wantBody))
	request.Header.Set("Idempotency-Key", uuid.NewString())
	terminalEntered := make(chan struct{})
	terminalBody := make(chan string, 1)
	terminal := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(terminalEntered)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		terminalBody <- string(body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, fmt.Sprintf("{\"received\":%d}", len(body)))
	})
	finished := make(chan struct {
		response *httptest.ResponseRecorder
		err      error
	}, 1)
	handler := s.trackContestBatchIngress(s.withIdempotencyLimit(s.contestBatchMultipartLimit())(terminal))
	go func() {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		finished <- struct {
			response *httptest.ResponseRecorder
			err      error
		}{response: response}
	}()

	if _, err := io.WriteString(writer, prefix); err != nil {
		t.Fatal(err)
	}
	seenReceiving := false
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for !seenReceiving {
		select {
		case message := <-progress:
			var event uploadProgress
			if err := json.Unmarshal([]byte(message.Payload), &event); err != nil {
				t.Fatalf("invalid progress event %q: %v", message.Payload, err)
			}
			if event.Phase == "receiving" && event.Bytes != nil && *event.Bytes > 0 {
				if event.TotalBytes == nil || *event.TotalBytes != int64(len(wantBody)) {
					t.Fatalf("receiving event has wrong total: %+v; want %d", event, len(wantBody))
				}
				seenReceiving = true
			}
		case <-deadline.C:
			t.Fatal("no nonzero receiving event arrived while the request body was held open")
		}
	}
	select {
	case <-terminalEntered:
		t.Fatal("terminal handler ran before the request body finished")
	default:
	}
	select {
	case result := <-finished:
		t.Fatalf("request completed while the body was held open: %v", result.err)
	default:
	}

	if _, err := io.WriteString(writer, suffix); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var final uploadProgress
	finalTimer := time.NewTimer(3 * time.Second)
	defer finalTimer.Stop()
	for final.Bytes == nil || *final.Bytes != int64(len(wantBody)) {
		select {
		case message := <-progress:
			if err := json.Unmarshal([]byte(message.Payload), &final); err != nil {
				t.Fatalf("invalid final progress event %q: %v", message.Payload, err)
			}
		case <-finalTimer.C:
			t.Fatalf("final exact byte count was not published; last event: %+v", final)
		}
	}
	if final.TotalBytes == nil || *final.TotalBytes != int64(len(wantBody)) {
		t.Fatalf("final total = %v, want %d", final.TotalBytes, len(wantBody))
	}

	var result struct {
		response *httptest.ResponseRecorder
		err      error
	}
	select {
	case result = <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not finish after the remainder was released")
	}
	if result.err != nil || result.response.Code != http.StatusAccepted {
		t.Fatalf("terminal response: err=%v status=%d body=%s", result.err, result.response.Code, result.response.Body.String())
	}
	select {
	case got := <-terminalBody:
		if got != wantBody {
			t.Fatalf("terminal body = %q, want %q", got, wantBody)
		}
	case <-time.After(time.Second):
		t.Fatal("terminal handler did not receive the exact request body")
	}
	var receipt struct {
		Received int `json:"received"`
	}
	if err := json.Unmarshal(result.response.Body.Bytes(), &receipt); err != nil || receipt.Received != len(wantBody) {
		t.Fatalf("terminal receipt = %s, err=%v", result.response.Body.String(), err)
	}
}
