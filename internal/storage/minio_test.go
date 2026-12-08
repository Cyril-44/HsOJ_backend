package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// s3Fixture exercises the real MinIO client's HTTP path with a minimal S3
// server. It is not a replacement for optional live MinIO integration tests.
func s3Fixture(t *testing.T) string {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == "GET" && r.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
			return
		}
		if strings.Count(strings.Trim(r.URL.Path, "/"), "/") == 0 {
			if r.Method == "GET" {
				fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
			}
			return
		}
		switch r.Method {
		case "PUT":
			if source := r.Header.Get("X-Amz-Copy-Source"); source != "" {
				raw, ok := objects["/"+strings.TrimPrefix(source, "/")]
				if !ok {
					w.WriteHeader(404)
					return
				}
				objects[r.URL.Path] = append([]byte(nil), raw...)
				w.Header().Set("Content-Type", "application/xml")
				fmt.Fprint(w, `<CopyObjectResult><ETag>"d41d8cd98f00b204e9800998ecf8427e"</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyObjectResult>`)
				return
			}
			var reader io.Reader = r.Body
			if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
				reader = httputil.NewChunkedReader(reader)
			}
			raw, err := io.ReadAll(reader)
			if err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			objects[r.URL.Path] = raw
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		case "GET", "HEAD":
			raw, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			if r.Method == "GET" {
				_, _ = io.Copy(w, bytes.NewReader(raw))
			}
		case "DELETE":
			delete(objects, r.URL.Path)
			w.WriteHeader(204)
		default:
			t.Errorf("unsupported S3 request: %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

func TestMinIOCategoryKeysAndBinaryContent(t *testing.T) {
	endpoint := s3Fixture(t)
	s, err := New(endpoint, "fixture-access", "fixture-secret", "fixture-bucket", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	raw := string([]byte{0, 1, 2, 3, 255})
	for _, category := range []Category{TestData, UserData, Assets} {
		file, err := s.Put(context.Background(), category, owner, "fixture-problem", raw, "application/octet-stream")
		if err != nil {
			t.Fatal(err)
		}
		if file.ObjectKey != file.ID {
			t.Fatalf("object key: %s", file.ObjectKey)
		}
		content, err := s.Get(context.Background(), file.ID)
		if err != nil || content != raw {
			t.Fatalf("binary roundtrip: %q %v", content, err)
		}
	}
}

func TestMinIOContestBatchInputStreamingRoundTrip(t *testing.T) {
	endpoint := s3Fixture(t)
	s, err := New(endpoint, "fixture-access", "fixture-secret", "fixture-batch-bucket", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	raw := strings.Repeat("batch-data-", 128)
	id, err := s.StoreContestBatchInput(context.Background(), owner, "application/json", strings.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := s.OpenContestBatchInput(context.Background(), owner, id)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	data, err := io.ReadAll(opened)
	if err != nil || string(data) != raw {
		t.Fatalf("stream roundtrip: bytes=%d err=%v", len(data), err)
	}
	if _, err := s.OpenContestBatchInput(context.Background(), uuid.New(), id); err != ErrNotFound {
		t.Fatalf("foreign owner read: %v", err)
	}
}
