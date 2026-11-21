package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"context"
	"github.com/google/uuid"

	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

// doKey is doJSON plus an Idempotency-Key header.
func doKey(t *testing.T, s *Server, method, path, token, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	record := httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	return record
}

// Acceptance 1: an empty draft saves; publishing an empty draft is rejected;
// reads never touch history.

// Acceptance 2 + 3 + 4: full save/refresh/restore roundtrip, publish content
// binding, type switch, atomic rollback and optimistic concurrency.

// Acceptance 5 + 6: the manager-only file preview.  Byte-accurate UTF-8
// threshold at 1024, no content for big/binary files, permission and
// ownership enforcement, independence from student download policies.
func TestTestdataFilePreviewBoundaries(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "preview-owner@hsoj.local")
	otherID, otherToken := fixUser(t, s, "preview-other@hsoj.local")
	for _, owner := range []previewProblem{{id: ownerID, slug: "preview-task"}, {id: otherID, slug: "other-task"}} {
		if _, err := s.problemService.CreateProblem(owner.id, problem.ProblemInput{
			Slug: owner.slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: owner.slug}}, TypeCode: "traditional",
			TimeLimitMS: 1000, MemoryLimitKB: 262144,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// JSON /files 只剩 assets：测试数据文件直接走存储服务（与物化 {text}
	// 资产的 TestAssetStore 同一条路径）。
	upload := func(owner uuid.UUID, slug, content, _ string) string {
		record, err := s.storageService.Put(context.Background(), storage.TestData, owner, slug, content, "text/plain")
		if err != nil {
			t.Fatalf("upload %s: %v", slug, err)
		}
		return record.ID
	}

	// 0, 1 and 1023 bytes are editable (UTF-8); 1024 and 1025 are not;
	// Chinese counts by UTF-8 bytes (341 chars × 3 = 1023 → editable, 342 × 3 = 1026 → not).
	empty := upload(ownerID, "preview-task", "", "")
	oneByte := upload(ownerID, "preview-task", "x", "")
	small := upload(ownerID, "preview-task", strings.Repeat("a", 1023), "")
	exact := upload(ownerID, "preview-task", strings.Repeat("a", 1024), "")
	over := upload(ownerID, "preview-task", strings.Repeat("a", 1025), "")
	chineseOK := upload(ownerID, "preview-task", strings.Repeat("中", 341), "")
	chineseBig := upload(ownerID, "preview-task", strings.Repeat("中", 342), "")
	binary := upload(ownerID, "preview-task", string([]byte{0, 1, 2, 3, 0xff}), "")
	foreign := upload(otherID, "other-task", "small", "")

	preview := func(token, slug, fileID string) *httptest.ResponseRecorder {
		return doJSON(t, s, http.MethodGet, "/problems/"+slug+"/testdata/files/"+fileID+"/preview", token, "")
	}
	assertEditable := func(fileID string, wantEditable bool, wantText string) {
		t.Helper()
		record := preview(ownerToken, "preview-task", fileID)
		if record.Code != http.StatusOK {
			t.Fatalf("preview %s: %d %s", fileID, record.Code, record.Body.String())
		}
		body := record.Body.String()
		if !strings.Contains(body, `"editable":`+fmt.Sprint(wantEditable)) {
			t.Fatalf("preview %s editable flag: %s", fileID, body)
		}
		if wantEditable && !strings.Contains(body, `"text":`+fmt.Sprintf("%q", wantText)) {
			t.Fatalf("preview %s text: %s", fileID, body)
		}
		if !wantEditable && strings.Contains(body, `"text"`) {
			t.Fatalf("preview %s must not carry content: %s", fileID, body)
		}
		_ = wantText
		if !strings.Contains(record.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("preview must be no-store")
		}
	}
	assertEditable(empty, true, "")
	assertEditable(oneByte, true, "x")
	assertEditable(small, true, strings.Repeat("a", 1023))
	assertEditable(exact, false, "")
	assertEditable(over, false, "")
	assertEditable(chineseOK, true, strings.Repeat("中", 341))
	assertEditable(chineseBig, false, "")
	assertEditable(binary, false, "")

	// Cross-problem file: hidden.
	if record := preview(ownerToken, "preview-task", foreign); record.Code != http.StatusNotFound {
		t.Fatalf("foreign testdata file must 404: %d", record.Code)
	}
	// No edit permission: rejected even though the problem is readable via grant.
	if _, err := grantProblem(s.problemService, ownerID, "preview-task", problem.GrantInput{
		Subject: problem.SubjectUser, SubjectID: otherID, Permission: problem.PermissionView, Effect: problem.EffectAllow, Reason: "viewer",
	}); err != nil {
		t.Fatal(err)
	}
	if record := preview(otherToken, "preview-task", small); record.Code != http.StatusForbidden {
		t.Fatalf("viewer preview must 403: %d %s", record.Code, record.Body.String())
	}
	// Missing file: 404.
	if record := preview(ownerToken, "preview-task", "00000000-0000-4000-8000-000000000000"); record.Code != http.StatusNotFound {
		t.Fatalf("missing file: %d", record.Code)
	}
	// Problem managers download testdata by default; the reader grant
	// (view-only) stays policy-gated — and the preview works regardless.
	if record := doJSON(t, s, http.MethodGet, "/personal/files/"+small+"/download-url", ownerToken, ""); record.Code != http.StatusOK {
		t.Fatalf("manager default download: %d %s", record.Code, record.Body.String())
	}
	if record := doJSON(t, s, http.MethodGet, "/personal/files/"+small+"/download-url", otherToken, ""); record.Code != http.StatusForbidden {
		t.Fatalf("reader must stay policy-gated: %d", record.Code)
	}
	assertEditable(small, true, strings.Repeat("a", 1023))
}

type previewProblem struct {
	id   uuid.UUID
	slug string
}

func extractFileID(t *testing.T, record *httptest.ResponseRecorder) string {
	t.Helper()
	body := record.Body.String()
	for _, key := range []string{`"fileId":"`, `"id":"`} {
		if start := strings.Index(body, key); start >= 0 {
			rest := body[start+len(key):]
			return rest[:strings.Index(rest, `"`)]
		}
	}
	t.Fatalf("no file id in response: %s", body)
	return ""
}

// 测试点引用题目文件空间（problem_file，左侧文件树）的文件是合法的：
// 手动编辑的测试点会回存到文件树。
