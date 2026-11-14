package api

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/storage"
)

type readSignalBody struct {
	io.ReadCloser
	done      chan struct{}
	remaining int
	once      sync.Once
}

func (b *readSignalBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.remaining -= n
	if err == io.EOF || b.remaining <= 0 {
		b.once.Do(func() { close(b.done) })
	}
	return n, err
}

func problemUploadRequest(t *testing.T, token, contents string) (*http.Request, []byte) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "same.in")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, contents); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/problems/queued-upload/files", bytes.NewReader(body.Bytes()))
	r.Header.Set("Content-Type", form.FormDataContentType())
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Recaptcha-Token", "problem_write")
	return r, body.Bytes()
}

func TestProblemUploadsReceiveConcurrentlyAndSaveFIFO(t *testing.T) {
	firstPut := make(chan struct{})
	allowFirstPut := make(chan struct{})
	var releaseFirstOnce sync.Once
	releaseFirst := func() { releaseFirstOnce.Do(func() { close(allowFirstPut) }) }
	secondPut := make(chan struct{})
	var puts int
	var putBodies []string
	var putMu sync.Mutex
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Has("location") {
			fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
			return
		}
		if r.Method != http.MethodPut {
			return
		}
		payload, _ := io.ReadAll(r.Body)
		putMu.Lock()
		puts++
		order := puts
		putBodies = append(putBodies, string(payload))
		putMu.Unlock()
		if order == 1 {
			close(firstPut)
			<-allowFirstPut
		} else if order == 2 {
			close(secondPut)
		}
		w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
	}))
	defer provider.Close()
	defer releaseFirst()
	s, token, _ := captchaBatchServer(t)
	owner, _ := s.auth.ParseAccess(token)
	mustCreateProblem(t, s, owner, "queued-upload", uuid.Nil, false, false)
	objects, err := storage.New(strings.TrimPrefix(provider.URL, "http://"), "fixture", "fixture", "fixture-bucket", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	objects.SetProblemFileRevisionHook(s.problemService.RecordFileRevision)
	objects.SetProblemFileHeadReader(s.problemService.CurrentFileManifest)
	s.storageService = objects

	makeRequest := func(content string) (*httptest.ResponseRecorder, <-chan struct{}, <-chan struct{}) {
		r, raw := problemUploadRequest(t, token, content)
		readDone := make(chan struct{})
		r.Body = &readSignalBody{ReadCloser: io.NopCloser(bytes.NewReader(raw)), done: readDone, remaining: len(raw)}
		withTestEditorVersion(s, r)
		w := httptest.NewRecorder()
		responseDone := make(chan struct{})
		go func() { s.Router().ServeHTTP(w, r); close(responseDone) }()
		return w, readDone, responseDone
	}
	firstResponse, _, firstDone := makeRequest("first upload")
	select {
	case <-firstPut:
	case <-time.After(3 * time.Second):
		t.Fatal("first upload never reached object storage")
	}
	secondResponse, secondReadDone, secondDone := makeRequest("second upload")
	select {
	case <-secondReadDone:
	case <-time.After(3 * time.Second):
		t.Fatal("second request could not finish receiving while the first save was active")
	}
	select {
	case <-secondPut:
		t.Fatal("second upload entered storage before the first save was released")
	default:
	}
	releaseFirst()
	for _, result := range []struct {
		response *httptest.ResponseRecorder
		done     <-chan struct{}
	}{{firstResponse, firstDone}, {secondResponse, secondDone}} {
		select {
		case <-result.done:
		case <-time.After(3 * time.Second):
			t.Fatal("upload handler did not finish")
		}
		if result.response.Code != http.StatusCreated {
			t.Fatalf("upload response %d: %s", result.response.Code, result.response.Body.String())
		}
	}
	firstRevision, firstErr := strconv.Atoi(firstResponse.Header().Get("X-HsOJ-Revision"))
	secondRevision, secondErr := strconv.Atoi(secondResponse.Header().Get("X-HsOJ-Revision"))
	secondBase, baseErr := strconv.Atoi(secondResponse.Header().Get("X-HsOJ-Base-Revision"))
	if firstErr != nil || secondErr != nil || baseErr != nil || secondRevision != firstRevision+1 || secondBase != firstRevision {
		t.Fatalf("stale upload revisions: first=%q second=%q base=%q", firstResponse.Header().Get("X-HsOJ-Revision"), secondResponse.Header().Get("X-HsOJ-Revision"), secondResponse.Header().Get("X-HsOJ-Base-Revision"))
	}
	select {
	case <-secondPut:
	case <-time.After(3 * time.Second):
		t.Fatal("second upload did not save after the first completed")
	}
	files := objects.ProblemFiles("queued-upload")
	if len(files) != 1 {
		t.Fatalf("expected one current path after ordered replacement, got %d", len(files))
	}
	putMu.Lock()
	defer putMu.Unlock()
	if len(putBodies) != 2 || !strings.Contains(putBodies[0], "first upload") || !strings.Contains(putBodies[1], "second upload") {
		t.Fatalf("FIFO object save order lost: %q", putBodies)
	}
}
