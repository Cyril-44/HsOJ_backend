package storage

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func TestPreviewReadsOnlyBoundedRangeAndKeepsUTF8(t *testing.T) {
	s, err := New("", "", "", "fixture", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("a", 1023) + "题" + strings.Repeat("b", 2<<20)
	f, err := s.Put(context.Background(), TestData, uuid.New(), "preview", content, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
			return
		}
		requests.Add(1)
		if r.Header.Get("Range") != "bytes=0-1027" {
			t.Errorf("unbounded preview request: %q", r.Header.Get("Range"))
		}
		http.ServeContent(w, r, f.ID, time.Unix(1, 0), bytes.NewReader([]byte(content)))
	}))
	defer server.Close()
	s.client, err = minio.New(strings.TrimPrefix(server.URL, "http://"), &minio.Options{Creds: credentials.NewStaticV4("fixture", "fixture-secret", "")})
	if err != nil {
		t.Fatal(err)
	}
	preview, size, truncated, err := s.Preview(context.Background(), f.ID)
	if err != nil || len(preview) != 1023 || !utf8.ValidString(preview) || !truncated || size != int64(len(content)) || requests.Load() != 1 {
		t.Fatalf("preview=%d bytes=%d truncated=%v requests=%d error=%v", len(preview), size, truncated, requests.Load(), err)
	}
}

func TestPreviewSmallExactBoundaryAndEmptyFiles(t *testing.T) {
	s, _ := New("", "", "", "fixture", false, nil)
	for _, content := range []string{"", "small\n", strings.Repeat("x", 1024), strings.Repeat("题", 1000)} {
		f, err := s.Put(context.Background(), TestData, uuid.New(), "preview", content, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		text, size, truncated, err := s.Preview(context.Background(), f.ID)
		if err != nil || len(text) > 1024 || !utf8.ValidString(text) || size != int64(len(content)) || truncated != (len(content) > len(text)) {
			t.Fatalf("invalid preview: %d %d %v %v", len(text), size, truncated, err)
		}
		if len(content) <= 1024 && text != content {
			t.Fatal("small file changed")
		}
		if err := s.SoftDelete(context.Background(), f.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Record(f.ID); err != ErrNotFound {
			t.Fatal("hidden file became a normal download")
		}
		pinned, _, _, err := s.Preview(context.Background(), f.ID)
		if err != nil || pinned != text {
			t.Fatal("hiding the live file lost its historical preview")
		}
	}
}
