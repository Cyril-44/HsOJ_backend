package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/storage"
)

func batchUploadRequest(t *testing.T, token string, build func(*multipart.Writer)) (*http.Request, []byte) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	build(form)
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/problems/upload-batch/files", bytes.NewReader(body.Bytes()))
	r.Header.Set("Content-Type", form.FormDataContentType())
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Recaptcha-Token", "problem_write")
	// Even an accidental JSON idempotency header must not cap a multipart body at 2 MiB.
	r.Header.Set("Idempotency-Key", uuid.NewString())
	return r, body.Bytes()
}

func writeBatchPart(t *testing.T, form *multipart.Writer, name, content string) {
	t.Helper()
	part, err := form.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
}

func TestProblemFileBatchOneVerificationAndRootPath(t *testing.T) {
	s, token, calls := captchaBatchServer(t)
	owner, _ := s.auth.ParseAccess(token)
	mustCreateProblem(t, s, owner, "upload-batch", uuid.Nil, false, false)
	large := strings.Repeat("x", 2<<20+1024)
	r, _ := batchUploadRequest(t, token, func(form *multipart.Writer) {
		form.WriteField("path", "nested")
		writeBatchPart(t, form, "first.in", large)
		form.WriteField("path", "")
		for i := 0; i < 30; i++ {
			writeBatchPart(t, form, fmt.Sprintf("%d.out", i), "\x00\xff\n")
		}
	})
	w := httptest.NewRecorder()

	withTestEditorVersion(s, r)
	s.Router().ServeHTTP(w, r)
	if w.Code != 201 || calls.Load() != 1 {
		t.Fatalf("batch: %d, checks=%d: %s", w.Code, calls.Load(), w.Body.String())
	}
	var result struct {
		Data struct {
			Items []storage.FileRecord `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Items) != 31 || result.Data.Items[0].Path != "nested/first.in" || result.Data.Items[1].Path != "0.out" {
		t.Fatalf("wrong count/order/directory: %+v", result.Data.Items)
	}
	for i, file := range result.Data.Items {
		want := "\x00\xff\n"
		if i == 0 {
			want = large
		}
		got, err := s.storageService.Get(context.Background(), file.ID)
		if err != nil || got != want {
			t.Fatalf("file %d did not round trip: %v", i, err)
		}
	}
}

func TestProblemFileBatchValidatesBeforeStoring(t *testing.T) {
	for _, mode := range []string{"duplicate", "invalid-path", "incomplete", "too-many"} {
		t.Run(mode, func(t *testing.T) {
			s := fixServer(t)
			owner, token := fixUser(t, s, mode+"@upload.local")
			mustCreateProblem(t, s, owner, "upload-batch", uuid.Nil, false, false)
			r, raw := batchUploadRequest(t, token, func(form *multipart.Writer) {
				writeBatchPart(t, form, "first.in", "valid")
				switch mode {
				case "duplicate":
					writeBatchPart(t, form, "first.in", "duplicate")
				case "invalid-path":
					form.WriteField("path", "../invalid")
				case "too-many":
					for i := 0; i < maxUploadFiles; i++ {
						writeBatchPart(t, form, fmt.Sprintf("%d.in", i), "")
					}
				default:
					writeBatchPart(t, form, "second.in", "incomplete")
				}
			})
			if mode == "incomplete" {
				r.Body = io.NopCloser(bytes.NewReader(raw[:len(raw)-12]))
			}
			w := httptest.NewRecorder()

			withTestEditorVersion(s, r)
			s.Router().ServeHTTP(w, r)
			if w.Code != 400 {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			if files := s.storageService.ProblemFiles("upload-batch"); len(files) != 0 {
				t.Fatalf("invalid batch stored %d files", len(files))
			}
		})
	}
}

func TestProblemFileBatchPublishesNothingOnStorageFailure(t *testing.T) {
	var puts atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Query().Has("location") {
			fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
			return
		}
		if r.Method != "PUT" {
			return
		}
		io.Copy(io.Discard, r.Body)
		if puts.Add(1) == 1 {
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(403)
		fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>Fixture storage failure</Message></Error>`)
	}))
	defer provider.Close()
	s := fixServer(t)
	owner, token := fixUser(t, s, "partial@upload.local")
	mustCreateProblem(t, s, owner, "upload-batch", uuid.Nil, false, false)
	store, err := storage.New(strings.TrimPrefix(provider.URL, "http://"), "fixture", "fixture", "fixture-bucket", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.storageService = store
	r, _ := batchUploadRequest(t, token, func(form *multipart.Writer) {
		for _, name := range []string{"first.in", "second.in", "third.in"} {
			writeBatchPart(t, form, name, "bytes")
		}
	})
	w := httptest.NewRecorder()

	withTestEditorVersion(s, r)
	s.Router().ServeHTTP(w, r)
	var result struct {
		Error struct {
			Code    string
			Details struct{ Items []storage.FileRecord }
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != 503 || result.Error.Code != "storage_error" || len(result.Error.Details.Items) != 0 {
		t.Fatalf("partial failure response: %d %s", w.Code, w.Body.String())
	}
	if puts.Load() != 2 || len(store.ProblemFiles("upload-batch")) != 0 {
		t.Fatal("continued storing after failure")
	}
}
