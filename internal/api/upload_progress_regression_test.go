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
			s.importDomainSource = func(context.Context) ([]string, error) { return []string{"0x0.st"}, nil }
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
	s.importDomainSource = func(context.Context) ([]string, error) { return []string{"0x0.st"}, nil }
	_, err := s.fetchImportObserved(context.Background(), "https://0x0.st/file", "", nil)
	var importErr *importError
	if err == nil || !errors.As(err, &importErr) || importErr.code != "import_too_large" || importErr.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized content length error = %#v, want import_too_large 413", err)
	}
}

func TestReceivingBodyCoalescesAndFinishesWithExactCount(t *testing.T) {
	var got [][2]int64
	body := &receivingBody{ReadCloser: io.NopCloser(strings.NewReader(strings.Repeat("x", 600<<10))), total: 600 << 10}
	body.emit = func(n, total int64) { got = append(got, [2]int64{n, total}) }
	buf := make([]byte, 64<<10)
	for {
		_, err := body.Read(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	body.finish()
	if len(got) != 2 || got[0] != [2]int64{64 << 10, 600 << 10} || got[1] != [2]int64{600 << 10, 600 << 10} {
		t.Fatalf("receiving updates = %v; expected first nonzero and final exact updates", got)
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	want := uploadProgress{Phase: "downloading", Bytes: progressInt(12), TotalBytes: progressInt(30)}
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
	// Hold a real multipart drive upload midway through its file part and make
	// sure the actor-scoped SSE stream reports bytes before the request ends.
	reader, writer := io.Pipe()
	uploadCtx, uploadCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer uploadCancel()
	requestUpload, err := http.NewRequestWithContext(uploadCtx, http.MethodPost, server.URL+"/personal/drive/entries?uploadId="+uploadID.String(), reader)
	if err != nil {
		t.Fatal(err)
	}
	requestUpload.Header.Set("Authorization", "Bearer "+token)
	requestUpload.Header.Set("Content-Type", "multipart/form-data; boundary=upload-progress")
	finishedUpload := make(chan error, 1)
	go func() {
		response, err := server.Client().Do(requestUpload)
		if err == nil {
			defer response.Body.Close()
			if response.StatusCode != http.StatusCreated {
				payload, _ := io.ReadAll(response.Body)
				err = fmt.Errorf("multipart upload status %d: %s", response.StatusCode, payload)
			}
		}
		finishedUpload <- err
	}()
	prefix := "--upload-progress\r\nContent-Disposition: form-data; name=\"expectedRevision\"\r\n\r\n0\r\n" +
		"--upload-progress\r\nContent-Disposition: form-data; name=\"directory\"\r\n\r\n\r\n" +
		"--upload-progress\r\nContent-Disposition: form-data; name=\"relativePath\"\r\n\r\na.txt\r\n" +
		"--upload-progress\r\nContent-Disposition: form-data; name=\"files\"; filename=\"a.txt\"\r\nContent-Type: text/plain\r\n\r\nabc"
	if _, err := io.WriteString(writer, prefix); err != nil {
		t.Fatal(err)
	}
	receivedBytes := false
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var progress uploadProgress
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &progress); err != nil {
			t.Fatal(err)
		}
		if progress.Phase == "receiving" && progress.Bytes != nil && *progress.Bytes > 0 {
			receivedBytes = true
			break
		}
	}
	if !receivedBytes {
		t.Fatalf("multipart body progress was not delivered before EOF: %v", scanner.Err())
	}
	select {
	case err := <-finishedUpload:
		t.Fatalf("multipart upload completed before body EOF: %v", err)
	default:
	}
	if _, err := io.WriteString(writer, "\r\n--upload-progress--\r\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finishedUpload:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("multipart upload did not finish after body EOF")
	}
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var progress uploadProgress
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &progress); err != nil {
			t.Fatal(err)
		}
		if progress.Phase == "committing" {
			break
		}
	}
	for scanner.Scan() && scanner.Text() != "" {
	}
	cancel()
	if scanner.Scan() {
		t.Fatalf("stream remained active after request cancellation: %q", scanner.Text())
	}
}
