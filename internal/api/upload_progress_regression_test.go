package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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
	"hsoj/internal/platform/config"
)

type gatedImportBody struct {
	first   bool
	release <-chan struct{}
}

func (b *gatedImportBody) Read(p []byte) (int, error) {
	if !b.first {
		b.first = true
		return copy(p, "abc"), nil
	}
	<-b.release
	return copy(p, "def"), io.EOF
}
func (*gatedImportBody) Close() error { return nil }

type importResponseTransport struct{ response *http.Response }

func (t importResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp := *t.response
	resp.Request = req
	return &resp, nil
}

func TestFetchImportObservedReportsBytesBeforeEOF(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length int64
		total  int64
	}{{"known length", 6, 6}, {"unknown length", -1, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			body := &gatedImportBody{release: release}
			s := &Server{importTransport: importResponseTransport{response: &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Body: body, ContentLength: tc.length,
			}}}
			updates := make(chan [2]int64, 8)
			done := make(chan error, 1)
			go func() {
				fetched, err := s.fetchImportObserved(context.Background(), "https://0x0.st/file", "", func(n, total int64) {
					updates <- [2]int64{n, total}
				})
				if err == nil && (fetched.Content != "abcdef" || fetched.Bytes != 6) {
					err = fmt.Errorf("unexpected fetched content: %+v", fetched)
				}
				done <- err
			}()

			for _, want := range [][2]int64{{0, tc.total}, {3, tc.total}} {
				select {
				case update := <-updates:
					if update != want {
						t.Fatalf("progress = %v, want %v", update, want)
					}
				case <-time.After(time.Second):
					t.Fatalf("missing progress %v before EOF", want)
				}
			}
			select {
			case err := <-done:
				t.Fatalf("fetch completed before gated EOF: %v", err)
			default:
			}
			close(release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("fetch did not finish after EOF")
			}
		})
	}
}

func TestFetchImportObservedRejectsOversizedContentLength(t *testing.T) {
	s := &Server{importTransport: importResponseTransport{response: &http.Response{
		StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), ContentLength: importMaxBytes + 1,
	}}}
	_, err := s.fetchImportObserved(context.Background(), "https://0x0.st/file", "", nil)
	var importErr *importError
	if err == nil || !errors.As(err, &importErr) || importErr.code != "import_too_large" || importErr.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized content length error = %#v, want import_too_large 413", err)
	}
}

func TestUploadProgressStreamSubscribesToActorUploadAndCancels(t *testing.T) {
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server required for live upload stream test")
	}
	root, err := os.MkdirTemp("", "hsoj-upload-redis-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "redis.sock")
	command := exec.Command(binary, "--port", "0", "--unixsocket", socket, "--save", "", "--appendonly", "no")
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = command.Process.Kill(); _ = command.Wait() }()
	admin := redis.NewClient(&redis.Options{Network: "unix", Addr: socket})
	defer admin.Close()
	readyCtx, readyCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer readyCancel()
	for {
		if err = admin.Ping(readyCtx).Err(); err == nil {
			break
		}
		select {
		case <-readyCtx.Done():
			t.Fatalf("redis did not become ready: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}

	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	closeFixture(t, s)
	actor, token, err := s.auth.Register("upload-stream@example.com", "password1234", "Upload")
	if err != nil {
		t.Fatal(err)
	}
	s.redis = admin
	server := httptest.NewServer(s.Router())
	defer server.Close()
	uploadID, otherUploadID := uuid.New(), uuid.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/uploads/"+uploadID.String()+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream response: %d %v", response.StatusCode, response.Header)
	}
	scanner := bufio.NewScanner(response.Body)
	if !scanner.Scan() || scanner.Text() != "event: stream.open" {
		t.Fatalf("first stream event = %q, err=%v", scanner.Text(), scanner.Err())
	}
	for scanner.Scan() && scanner.Text() != "" {
	}
	if scanner.Err() != nil {
		t.Fatal(scanner.Err())
	}
	// These messages must not arrive on this actor/upload subscription.
	for _, channel := range []string{
		"hsoj:upload:" + uuid.NewString() + ":" + uploadID.String(),
		"hsoj:upload:" + actor.ID.String() + ":" + otherUploadID.String(),
	} {
		if err := admin.Publish(context.Background(), channel, `{"phase":"wrong"}`).Err(); err != nil {
			t.Fatal(err)
		}
	}
	want := uploadProgress{Phase: "downloading", Bytes: 12, TotalBytes: 30}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Publish(context.Background(), "hsoj:upload:"+actor.ID.String()+":"+uploadID.String(), string(wantJSON)).Err(); err != nil {
		t.Fatal(err)
	}
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "data: ") {
			if got := strings.TrimPrefix(scanner.Text(), "data: "); got != string(wantJSON) {
				t.Fatalf("progress payload = %s, want %s", got, wantJSON)
			}
			for scanner.Scan() && scanner.Text() != "" {
			}
			break
		}
	}
	if scanner.Err() != nil {
		t.Fatal(scanner.Err())
	}
	cancel()
	if scanner.Scan() {
		t.Fatalf("stream remained active after request cancellation: %q", scanner.Text())
	}
}
