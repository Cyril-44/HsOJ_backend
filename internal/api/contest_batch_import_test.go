package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/contestarchive"
)

type batchRetryTransport struct {
	statuses []int
	headers  []string
	calls    int
}

type unknownLengthTransport struct{ body string }

func (t unknownLengthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{Status: "200 OK", StatusCode: http.StatusOK, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(t.body)), ContentLength: -1, Request: req}, nil
}

func (t *batchRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	i := t.calls
	t.calls++
	status := t.statuses[min(i, len(t.statuses)-1)]
	header := http.Header{}
	if i < len(t.headers) && t.headers[i] != "" {
		header.Set("Retry-After", t.headers[i])
	}
	return &http.Response{Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), StatusCode: status,
		Header: header, Body: io.NopCloser(strings.NewReader("file")), ContentLength: 4, Request: req}, nil
}

func TestFetchContestBatchImportBoundedRetry(t *testing.T) {
	t.Run("zero second retry succeeds", func(t *testing.T) {
		transport := &batchRetryTransport{statuses: []int{429, 200}, headers: []string{"0"}}
		s, _ := importFixture(t, nil, false)
		s.importTransport = transport
		fetched, err := s.fetchContestBatchImport(context.Background(), "https://0x0.st/file", "", s.cfg.ContestBatch.MaxUploadBytes, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer fetched.Close()
		data, err := io.ReadAll(fetched.File)
		if err != nil || string(data) != "file" || transport.calls != 2 {
			t.Fatalf("fetch=%#v err=%v calls=%d", fetched, err, transport.calls)
		}
	})

	for _, tc := range []struct {
		name   string
		header string
	}{
		{name: "missing"},
		{name: "long", header: "16"},
		{name: "invalid", header: "tomorrow"},
	} {
		t.Run(tc.name+" header does not retry", func(t *testing.T) {
			transport := &batchRetryTransport{statuses: []int{429}, headers: []string{tc.header}}
			s, _ := importFixture(t, nil, false)
			s.importTransport = transport
			_, err := s.fetchContestBatchImport(context.Background(), "https://0x0.st/file", "", s.cfg.ContestBatch.MaxUploadBytes, nil)
			var importErr *importError
			if !errors.As(err, &importErr) || importErr.code != "import_rate_limited" || transport.calls != 1 {
				t.Fatalf("err=%v calls=%d", err, transport.calls)
			}
			if tc.header == "16" && importErr.details["retryAfterSeconds"] != 16 {
				t.Fatalf("retry metadata: %#v", importErr.details)
			}
		})
	}
}

func TestParseImportRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  int
		valid bool
	}{
		{value: "15", want: 15, valid: true},
		{value: now.Add(10 * time.Second).Format(http.TimeFormat), want: 10, valid: true},
		{value: "999999999999999999999", want: 86400, valid: true},
		{value: "", valid: false},
	} {
		got, valid := parseImportRetryAfter(tc.value, now)
		if got != tc.want || valid != tc.valid {
			t.Errorf("parseImportRetryAfter(%q) = (%d, %v), want (%d, %v)", tc.value, got, valid, tc.want, tc.valid)
		}
	}
}

func TestContestBatchImportEnforcesArchiveLimit(t *testing.T) {
	t.Run("unknown length stops at internal limit", func(t *testing.T) {
		s, _ := importFixture(t, nil, false)
		s.importTransport = unknownLengthTransport{body: "12345"}
		_, err := s.fetchContestBatchImport(context.Background(), "https://0x0.st/file", "", 4, nil)
		var importErr *importError
		if !errors.As(err, &importErr) || importErr.code != "import_too_large" || importErr.details["limit"] != int64(4) {
			t.Fatalf("err=%v", err)
		}
	})

	t.Run("declared archive oversize rejected before reading", func(t *testing.T) {
		stub := &importStub{responses: map[string]stubResponse{
			"https://0x0.st/file": {status: http.StatusOK, headers: map[string]string{"Content-Length": fmt.Sprint(contestarchive.MaxZIPBytes + 1)}, body: ""},
		}}
		s, _ := importFixture(t, stub, false)
		_, err := s.fetchContestBatchImport(context.Background(), "https://0x0.st/file", "", s.cfg.ContestBatch.MaxUploadBytes, nil)
		var importErr *importError
		if !errors.As(err, &importErr) || importErr.code != "import_too_large" || importErr.details["limit"] != contestarchive.MaxZIPBytes {
			t.Fatalf("err=%v", err)
		}
	})
}

var _ http.RoundTripper = (*batchRetryTransport)(nil)

func TestContestBatchLinksShareUploadAndSourceBudgets(t *testing.T) {
	first := makeFlatZIP(t, map[string]string{"alice/A.cpp": "123"})
	second := makeFlatZIP(t, map[string]string{"bob/A.cpp": "4567"})
	stub := &importStub{responses: map[string]stubResponse{
		"https://0x0.st/a.zip": {status: http.StatusOK, body: string(first)},
		"https://0x0.st/b.zip": {status: http.StatusOK, body: string(second)},
	}}
	s, _ := importFixture(t, stub, false)
	size := int64(len(first) + len(second))
	for _, tc := range []struct {
		name             string
		upload, expanded int64
		wantCode         string
	}{
		{"exact", size, 7, ""},
		{"combined download too large", size - 1, 7, "import_too_large"},
		{"combined sources too large", size, 6, "contest_batch_source_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.cfg.ContestBatch.MaxUploadBytes = tc.upload
			s.cfg.ContestBatch.MaxSourceBytes = tc.expanded
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"urls":["https://0x0.st/a.zip","https://0x0.st/b.zip"]}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			got, n, ok := s.parseContestBatchRequest(w, req, uuid.New(), uuid.New(), uuid.Nil, false, []contestarchive.ProblemSpec{{Label: "A"}})
			if tc.wantCode == "" {
				if !ok || len(got.Sources) != 2 || n != size {
					t.Fatalf("sources=%d bytes=%d response=%s", len(got.Sources), n, w.Body)
				}
			} else if ok || !strings.Contains(w.Body.String(), tc.wantCode) {
				t.Fatalf("expected %s, got %d %s", tc.wantCode, w.Code, w.Body)
			}
		})
	}
}
