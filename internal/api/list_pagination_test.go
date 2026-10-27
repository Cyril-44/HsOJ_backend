package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Server-side pagination for the problems and submissions listings.

func TestProblemListPagination(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "pg-owner@hsoj.local")
	for i := 0; i < 7; i++ {
		mustCreateProblem(t, s, ownerID, fmt.Sprintf("pg-%02d", i), uuid.Nil, true, false)
	}

	fetch := func(query string) (items []string, total, page, pageSize int) {
		request := httptest.NewRequest(http.MethodGet, "/problems"+query, nil)
		request.Header.Set("Authorization", "Bearer "+ownerToken)
		record := httptest.NewRecorder()

		withTestEditorVersion(s, request)
		s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusOK {
			t.Fatalf("list %s: %d %s", query, record.Code, record.Body.String())
		}
		var response struct {
			Data struct {
				Items []struct{ Slug string } `json:"items"`
				Total int                     `json:"total"`
				Page  int                     `json:"page"`
				Size  int                     `json:"pageSize"`
			} `json:"data"`
		}
		if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return mapSlugs(response.Data.Items), response.Data.Total, response.Data.Page, response.Data.Size
	}

	// Default: one 50-page but with total reported.
	items, total, page, size := fetch("")
	if len(items) != 7 || total != 7 || page != 1 || size != 50 {
		t.Fatalf("defaults: %d items total=%d page=%d size=%d", len(items), total, page, size)
	}

	// 3 per page: page 1 and 3, out-of-range page collapses to empty.
	items, total, page, size = fetch("?pageSize=3")
	if len(items) != 3 || total != 7 || page != 1 || size != 3 || items[0] != "pg-00" {
		t.Fatalf("page 1: %v total=%d", items, total)
	}
	items, _, page, _ = fetch("?pageSize=3&page=3")
	if len(items) != 1 || page != 3 || items[0] != "pg-06" {
		t.Fatalf("last page: %v page=%d", items, page)
	}
	if items, _, _, _ = fetch("?pageSize=3&page=9"); len(items) != 0 {
		t.Fatalf("out-of-range page should be empty: %v", items)
	}

	// Search composes with pagination (server-side q; only pg-05 matches).
	items, total, _, _ = fetch("?q=pg-05&pageSize=2")
	if total != 1 || len(items) != 1 || items[0] != "pg-05" {
		t.Fatalf("search+page: %v total=%d", items, total)
	}
	// pageSize is capped at 100.
	_, _, _, size = fetch("?pageSize=5000")
	if size != 100 {
		t.Fatalf("pageSize cap: %d", size)
	}
}

func mapSlugs(items []struct{ Slug string }) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.Slug)
	}
	return out
}

func TestSubmissionsPaginationAndUserSearch(t *testing.T) {
	f := newSubFilterFixture(t)
	// The author owns 7 submissions (see the fixture).

	page := func(t *testing.T, query string) (count, total int) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/submissions"+query, nil)
		request.Header.Set("Authorization", "Bearer "+f.authorToken)
		record := httptest.NewRecorder()

		withTestEditorVersion(f.s, request)
		f.s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusOK {
			t.Fatalf("list %s: %d %s", query, record.Code, record.Body.String())
		}
		var response struct {
			Data struct {
				Items []json.RawMessage `json:"items"`
				Total int               `json:"total"`
			} `json:"data"`
		}
		if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return len(response.Data.Items), response.Data.Total
	}

	// Page mode: 3 per page over 7 records.
	count, total := page(t, "?pageSize=3")
	if count != 3 || total != 7 {
		t.Fatalf("page 1: count=%d total=%d", count, total)
	}
	count, total = page(t, "?pageSize=3&page=3")
	if count != 1 || total != 7 {
		t.Fatalf("last page: count=%d total=%d", count, total)
	}

	// q search composes (slug substring) with pagination.
	count, total = page(t, "?pageSize=2&q=sf-root-b")
	if count != 2 || total != 2 {
		t.Fatalf("q+page: count=%d total=%d", count, total)
	}

	// user search: all fixture accounts share the display name "Fixer";
	// register a uniquely named user to prove name scoping.
	_, _, _ = f.s.auth.Register("pg-loner@hsoj.local", "password1234", "Lonely Ranger")
	count, total = page(t, "?pageSize=50&user="+url.QueryEscape("Lonely Ranger"))
	if count != 0 || total != 0 {
		t.Fatalf("loner has no submissions: count=%d total=%d", count, total)
	}
	count, total = page(t, "?pageSize=4&user="+url.QueryEscape("Fixer"))
	if count != 4 || total != 7 {
		t.Fatalf("author by name: count=%d total=%d", count, total)
	}
	count, total = page(t, "?pageSize=50&user="+f.authorID.String())
	if count != 7 || total != 7 {
		t.Fatalf("author by uuid: count=%d total=%d", count, total)
	}
	// Unknown name → empty page, not the unfiltered history.
	count, total = page(t, "?pageSize=50&user=definitely-not-a-user")
	if count != 0 || total != 0 {
		t.Fatalf("unknown user: count=%d total=%d", count, total)
	}

	// Cursor mode still works (no page params → nextCursor contract).
	request := httptest.NewRequest(http.MethodGet, "/submissions?limit=3", nil)
	request.Header.Set("Authorization", "Bearer "+f.authorToken)
	record := httptest.NewRecorder()

	withTestEditorVersion(f.s, request)
	f.s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !json.Valid(record.Body.Bytes()) {
		t.Fatalf("cursor mode: %d", record.Code)
	}
}

func TestProblemFileSpace(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "pfs-owner@hsoj.local")
	_, outsiderToken := fixUser(t, s, "pfs-outsider@hsoj.local")
	mustCreateProblem(t, s, ownerID, "pfs-probe", uuid.Nil, true, false)

	// Upload two named files (multipart).
	body := &bytes.Buffer{}
	form := multipart.NewWriter(body)
	for _, name := range []string{"a.in", "a.out"} {
		part, err := form.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, "1 2\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/problems/pfs-probe/files", body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record := httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", record.Code, record.Body.String())
	}
	var uploaded struct {
		Data struct {
			Items []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				Path string `json:"path"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &uploaded); err != nil || len(uploaded.Data.Items) != 2 {
		t.Fatalf("upload decode: %v %s", err, record.Body.String())
	}
	// The web tree reads `path`（虚拟目录相对路径）；it must be present.
	for _, item := range uploaded.Data.Items {
		if item.Path == "" {
			t.Fatalf("upload item missing path: %+v", item)
		}
	}

	// List carries names; outsiders are rejected.
	request = httptest.NewRequest(http.MethodGet, "/problems/pfs-probe/files", nil)
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("list: %d", record.Code)
	}
	var listed struct {
		Data struct {
			Items []struct {
				Name string `json:"name"`
				Path string `json:"path"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &listed); err != nil || len(listed.Data.Items) != 2 {
		t.Fatalf("list decode: %v %s", err, record.Body.String())
	}
	for _, item := range listed.Data.Items {
		if item.Path != item.Name {
			t.Fatalf("list item path != name: %+v", item)
		}
		if item.Name != "a.in" && item.Name != "a.out" {
			t.Fatalf("unexpected name %q", item.Name)
		}
	}
	request = httptest.NewRequest(http.MethodGet, "/problems/pfs-probe/files", nil)
	request.Header.Set("Authorization", "Bearer "+outsiderToken)
	record = httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("outsider list: %d", record.Code)
	}

	// Path-aware upload (folder drop semantics) into a subdirectory.
	body.Reset()
	form = multipart.NewWriter(body)
	form.WriteField("path", "cases/sub")
	part, _ := form.CreateFormFile("file", "1.in")
	io.WriteString(part, "1 2\n")
	form.Close()
	request = httptest.NewRequest(http.MethodPost, "/problems/pfs-probe/files", body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("path upload: %d %s", record.Code, record.Body.String())
	}
	var nested struct {
		Data struct {
			Items []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"items"`
		} `json:"data"`
	}
	json.Unmarshal(record.Body.Bytes(), &nested)
	if nested.Data.Items[0].Name != "cases/sub/1.in" {
		t.Fatalf("nested path: %q", nested.Data.Items[0].Name)
	}

	// Move it.
	request = httptest.NewRequest(http.MethodPatch, "/problems/pfs-probe/files/"+nested.Data.Items[0].ID, strings.NewReader(`{"path":"moved/1.in"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("move: %d %s", record.Code, record.Body.String())
	}

	// `..` traversal is rejected.
	request = httptest.NewRequest(http.MethodPatch, "/problems/pfs-probe/files/"+nested.Data.Items[0].ID, strings.NewReader(`{"path":"../escape"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("traversal: %d", record.Code)
	}

	// Delete removes the entry.
	request = httptest.NewRequest(http.MethodDelete, "/problems/pfs-probe/files/"+uploaded.Data.Items[0].ID, nil)
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", record.Code, record.Body.String())
	}
}
