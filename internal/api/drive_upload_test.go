package api

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func driveMultipartRequest(t *testing.T, token string, build func(*multipart.Writer)) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	build(form)
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/drives/me/nodes", bytes.NewReader(body.Bytes()))
	r.Header.Set("Content-Type", form.FormDataContentType())
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Recaptcha-Token", "file_write")
	// Multipart must never enter the 2 MiB JSON replay buffer.
	r.Header.Set("Idempotency-Key", uuid.NewString())
	return r
}

func TestDriveMultipartBinaryAndVersionHistory(t *testing.T) {
	s, token, calls := captchaBatchServer(t)
	owner, _ := s.auth.ParseAccess(token)
	content := strings.Repeat("\x00\xff\r\n", 600000)
	r := driveMultipartRequest(t, token, func(form *multipart.Writer) {
		writeBatchPart(t, form, "fixture.bin", content)
	})
	w := httptest.NewRecorder()

	s.Router().ServeHTTP(w, r)
	if w.Code != 201 || calls.Load() != 1 {
		t.Fatalf("upload: %d, checks=%d: %s", w.Code, calls.Load(), w.Body.String())
	}
	node := importEnvelope(t, w)
	if node["name"] != "fixture.bin" || node["size"] != float64(len(content)) {
		t.Fatalf("invalid file metadata: %+v", node)
	}
	firstID := node["fileId"].(string)
	got, err := s.storageService.Get(context.Background(), firstID)
	if err != nil || got != content {
		t.Fatalf("binary bytes changed: %v", err)
	}
	r = driveMultipartRequest(t, token, func(form *multipart.Writer) {
		form.WriteField("nodeId", node["id"].(string))
		form.WriteField("name", "ignored-name.txt")
		writeBatchPart(t, form, "new.txt", "second version\n")
	})
	w = httptest.NewRecorder()

	s.Router().ServeHTTP(w, r)
	if w.Code != 201 || calls.Load() != 2 {
		t.Fatalf("new version: %d, checks=%d: %s", w.Code, calls.Load(), w.Body.String())
	}
	next := importEnvelope(t, w)
	if next["id"] != node["id"] || next["name"] != "fixture.bin" || next["version"] != float64(2) || next["fileId"] == firstID {
		t.Fatalf("incorrect version transition: %+v", next)
	}
	versions, err := s.storageService.Versions(owner, uuid.MustParse(node["id"].(string)))
	if err != nil || len(versions) != 2 {
		t.Fatalf("immutable versions: %+v, %v", versions, err)
	}
	got, err = s.storageService.Get(context.Background(), firstID)
	if err != nil || got != content {
		t.Fatalf("old bytes changed: %v", err)
	}
}

type driveReadCounter struct{ reads int }

func (r *driveReadCounter) Read([]byte) (int, error) { r.reads++; return 0, io.EOF }

func TestDriveMultipartChecksBeforeReadingBody(t *testing.T) {
	s, token := importFixture(t, nil, true)
	for _, mode := range []string{"anonymous", "missing-captcha", "too-large"} {
		t.Run(mode, func(t *testing.T) {
			body := &driveReadCounter{}
			r := httptest.NewRequest("POST", "/drives/me/nodes", body)
			r.Header.Set("Content-Type", "multipart/form-data; boundary=fixture")
			want := 401
			if mode != "anonymous" {
				r.Header.Set("Authorization", "Bearer "+token)
				want = 403
			}
			if mode == "too-large" {
				r.Header.Set("X-Recaptcha-Token", "file_write")
				r.ContentLength = maxMultipartBytes + 1
				want = 413
			}
			w := httptest.NewRecorder()

			s.Router().ServeHTTP(w, r)
			if w.Code != want || body.reads != 0 {
				t.Fatalf("status=%d, reads=%d: %s", w.Code, body.reads, w.Body.String())
			}
		})
	}
}

func TestDriveMultipartInvalidRequestsDoNotAppendVersions(t *testing.T) {
	for _, mode := range []string{"second-file", "late-metadata", "duplicate-metadata", "oversized-metadata", "invalid-node", "missing-file", "incomplete", "foreign-node"} {
		t.Run(mode, func(t *testing.T) {
			s, token := importFixture(t, nil, true)
			owner, _ := s.auth.ParseAccess(token)
			node, err := s.storageService.Upload(context.Background(), owner, "existing.txt", "text/plain", "original")
			if err != nil {
				t.Fatal(err)
			}
			r := driveMultipartRequest(t, token, func(form *multipart.Writer) {
				if mode == "invalid-node" {
					form.WriteField("nodeId", "invalid")
				} else {
					form.WriteField("nodeId", node.ID)
				}
				if mode == "missing-file" {
					return
				}
				if mode == "oversized-metadata" {
					form.WriteField("name", strings.Repeat("x", 4097))
				}
				if mode == "duplicate-metadata" {
					form.WriteField("nodeId", node.ID)
				}
				writeBatchPart(t, form, "new.txt", "changed")
				if mode == "second-file" {
					writeBatchPart(t, form, "second.txt", "second")
				}
				if mode == "late-metadata" {
					form.WriteField("name", "late.txt")
				}
			})
			want := 400
			if mode == "incomplete" {
				body, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body[:len(body)-12]))
			}
			if mode == "foreign-node" {
				_, other := fixUser(t, s, "other@drive-upload.local")
				r.Header.Set("Authorization", "Bearer "+other)
				want = 403
			}
			w := httptest.NewRecorder()

			s.Router().ServeHTTP(w, r)
			if w.Code != want {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			versions, err := s.storageService.Versions(owner, uuid.MustParse(node.ID))
			if err != nil || len(versions) != 1 {
				t.Fatalf("invalid request changed history: %+v, %v", versions, err)
			}
		})
	}
}

func TestDriveJSONStillReplaysIdempotentWrites(t *testing.T) {
	s, token := importFixture(t, nil, true)
	key := uuid.NewString()
	var first string
	for i := 0; i < 2; i++ {
		r := httptest.NewRequest("POST", "/drives/me/nodes", strings.NewReader(`{"name":"notes.txt","content":"fixture"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Recaptcha-Token", "file_write")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()

		s.Router().ServeHTTP(w, r)
		if w.Code != 201 {
			t.Fatalf("JSON upload %d: %d %s", i, w.Code, w.Body.String())
		}
		if i == 0 {
			first = w.Body.String()
		} else if first != w.Body.String() || w.Header().Get("X-Idempotent-Replay") != "true" {
			t.Fatal("JSON upload did not replay the original write")
		}
	}
}
