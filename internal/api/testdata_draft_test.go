package api

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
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
func TestDraftEmptySavesAndEmptyPublishRejected(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "draft-empty@hsoj.local")
	if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "draft-empty", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Empty"}}, TypeCode: "traditional",
		Visibility: problem.VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}

	// version=0 view: no draft yet, defaults with one empty default group.
	record := doJSON(t, s, http.MethodGet, "/problems/draft-empty/testdata/draft", ownerToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"version":0`) ||
		!strings.Contains(record.Body.String(), `"name":"default"`) {
		t.Fatalf("seed draft: %d %s", record.Code, record.Body.String())
	}

	// An empty (work-in-progress) draft saves fine.
	record = doJSON(t, s, http.MethodPut, "/problems/draft-empty/testdata/draft", ownerToken,
		`{"expectedVersion":0,"typeCode":"traditional","subtaskMode":false,"groups":[],"reason":"手动保存测试数据草稿"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"version":1`) {
		t.Fatalf("empty draft save: %d %s", record.Code, record.Body.String())
	}

	// Publishing the empty draft is rejected…
	record = doJSON(t, s, http.MethodPost, "/problems/draft-empty/testdata/publish", ownerToken,
		`{"expectedVersion":1,"typeCode":"traditional","subtaskMode":false,"groups":[],"reason":"保存当前测试数据草稿并发布"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("empty publish must 400: %d %s", record.Code, record.Body.String())
	}
	// …and the rejection appended no history.
	history := doJSON(t, s, http.MethodGet, "/problems/draft-empty/testdata/draft/history", ownerToken, "")
	if history.Code != http.StatusOK || !strings.Contains(history.Body.String(), `"version":1`) ||
		strings.Contains(history.Body.String(), `"version":2`) {
		t.Fatalf("history must be untouched: %s", history.Body.String())
	}
}

// Acceptance 2 + 3 + 4: full save/refresh/restore roundtrip, publish content
// binding, type switch, atomic rollback and optimistic concurrency.
func TestDraftPublishRestoreAndConflicts(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "draft-owner@hsoj.local")
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "draft-task", Branches: []problem.LocalizedContent{{Branch: "zh-CN", Title: "草稿题"}}, TypeCode: "traditional",
		Visibility: problem.VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(ownerID, "draft-task", created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}

	caseJSON := func(input, answer string) string {
		return fmt.Sprintf(`{"type":"traditional","input":{"text":%q},"expectedOutput":{"text":%q}}`, input, answer)
	}
	body := func(version int, input, answer, reason string) string {
		return fmt.Sprintf(`{"expectedVersion":%d,"typeCode":"traditional","subtaskMode":false,"reason":%q,
			"groups":[{"name":"samples","scoringType":"sum","score":100,"cases":[%s]}]}`,
			version, reason, caseJSON(input, answer))
	}

	// Save v1, v2; refresh reads back exactly what was saved.
	v1 := doJSON(t, s, http.MethodPut, "/problems/draft-task/testdata/draft", ownerToken, body(0, "1", "2", "first"))
	if v1.Code != http.StatusOK {
		t.Fatalf("save v1: %d %s", v1.Code, v1.Body.String())
	}
	v1InputFile := extractFileID(t, v1)
	record := doJSON(t, s, http.MethodPut, "/problems/draft-task/testdata/draft", ownerToken, body(1, "3", "4", "second"))
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"version":2`) {
		t.Fatalf("save v2: %d %s", record.Code, record.Body.String())
	}
	refreshed := doJSON(t, s, http.MethodGet, "/problems/draft-task/testdata/draft", ownerToken, "")
	if !strings.Contains(refreshed.Body.String(), `"version":2`) || !strings.Contains(refreshed.Body.String(), `"fileId"`) ||
		strings.Contains(refreshed.Body.String(), `"text"`) {
		t.Fatalf("refresh must carry file refs, never content: %s", refreshed.Body.String())
	}

	// Stale expectedVersion never overwrites (acceptance 4).
	record = doJSON(t, s, http.MethodPut, "/problems/draft-task/testdata/draft", ownerToken, body(1, "5", "6", "stale"))
	if record.Code != http.StatusConflict || !strings.Contains(record.Body.String(), "draft_conflict") {
		t.Fatalf("stale save: %d %s", record.Code, record.Body.String())
	}
	current := doJSON(t, s, http.MethodGet, "/problems/draft-task/testdata/draft", ownerToken, "")
	if strings.Contains(current.Body.String(), `"5"`) {
		t.Fatalf("stale save overwrote the newer draft: %s", current.Body.String())
	}

	// Publish binds exactly the submitted content (acceptance 3) and is
	// idempotent under the same Idempotency-Key + body.
	publishBody := body(2, "7", "8", "保存当前测试数据草稿并发布")
	first := doKey(t, s, http.MethodPost, "/problems/draft-task/testdata/publish", ownerToken, "publish-once", publishBody)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"publishedRevisionId"`) {
		t.Fatalf("publish: %d %s", first.Code, first.Body.String())
	}
	replay := doKey(t, s, http.MethodPost, "/problems/draft-task/testdata/publish", ownerToken, "publish-once", publishBody)
	if replay.Code != http.StatusOK || replay.Body.String() != first.Body.String() {
		t.Fatalf("idempotent replay must return the first result: %d %s", replay.Code, replay.Body.String())
	}
	published, err := s.problemService.LatestPublishedTestData(ownerID, "draft-task")
	if err != nil {
		t.Fatal(err)
	}
	if input, _ := s.storageService.Get(t.Context(), published.Groups[0].Cases[0].Input.FileID.String()); input != "7" {
		t.Fatalf("published content drifted: %q", input)
	}
	if v := doJSON(t, s, http.MethodGet, "/problems/draft-task/testdata/draft", ownerToken, ""); !strings.Contains(v.Body.String(), `"version":3`) {
		t.Fatalf("publish must append draft history: %s", v.Body.String())
	}

	// Restore: full content of version 1 becomes a new current draft.
	restore := doJSON(t, s, http.MethodPost, "/problems/draft-task/testdata/draft/restore", ownerToken,
		`{"version":1,"expectedVersion":3,"reason":"恢复测试数据草稿历史版本 #1"}`)
	if restore.Code != http.StatusOK || !strings.Contains(restore.Body.String(), `"version":4`) ||
		!strings.Contains(restore.Body.String(), v1InputFile) {
		t.Fatalf("restore must bring back version 1's exact file references: %d %s", restore.Code, restore.Body.String())
	}

	// Type switch without a matching judge config rolls back atomically:
	// no new draft history, no new published data (acceptance 3).
	switchBody := `{"expectedVersion":4,"typeCode":"interactive","subtaskMode":false,
		"reason":"尝试发布交互题","groups":[{"name":"g","scoringType":"sum","score":100,
		"cases":[{"type":"interactive"}]}]}`
	if record := doJSON(t, s, http.MethodPost, "/problems/draft-task/testdata/publish", ownerToken, switchBody); record.Code != http.StatusBadRequest {
		t.Fatalf("interactive switch without interactor must 400: %d %s", record.Code, record.Body.String())
	}
	if v := doJSON(t, s, http.MethodGet, "/problems/draft-task/testdata/draft", ownerToken, ""); !strings.Contains(v.Body.String(), `"version":4`) {
		t.Fatalf("failed publish must not append history: %s", v.Body.String())
	}
	detail, err := s.problemService.Problem(ownerID, "draft-task")
	if err != nil || detail.CurrentRevision.TypeCode != "traditional" {
		t.Fatalf("failed publish must not change the problem type: %+v %v", detail.CurrentRevision, err)
	}

	// Non-editors never see the draft workspace (acceptance 6).
	_, viewerToken := fixUser(t, s, "draft-viewer@hsoj.local")
	if record := doJSON(t, s, http.MethodGet, "/problems/draft-task/testdata/draft", viewerToken, ""); record.Code == http.StatusOK {
		t.Fatalf("viewer must not read drafts: %d", record.Code)
	}
	if record := doJSON(t, s, http.MethodPut, "/problems/draft-task/testdata/draft", viewerToken, body(4, "9", "9", "intrude")); record.Code == http.StatusOK {
		t.Fatalf("viewer must not save drafts: %d", record.Code)
	}
}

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
			Visibility: problem.VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144,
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
	if _, err := s.problemService.CreateGrant(ownerID, "preview-task", problem.GrantInput{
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
	if record := doJSON(t, s, http.MethodGet, "/files/"+small+"/download-url", ownerToken, ""); record.Code != http.StatusOK {
		t.Fatalf("manager default download: %d %s", record.Code, record.Body.String())
	}
	if record := doJSON(t, s, http.MethodGet, "/files/"+small+"/download-url", otherToken, ""); record.Code != http.StatusForbidden {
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
func TestDraftAssetFromProblemFileSpace(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "draft-pf@hsoj.local")
	if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "draft-pf", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "PF"}}, TypeCode: "traditional",
		Visibility: problem.VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}

	// 上传两个配对文件到题目文件空间。
	body := &bytes.Buffer{}
	form := multipart.NewWriter(body)
	for _, name := range []string{"1.in", "1.ans"} {
		part, err := form.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, "42\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/problems/draft-pf/files", body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("problem-file upload: %d %s", record.Code, record.Body.String())
	}
	ids := regexp.MustCompile(`"id":"([0-9a-f-]{36})"`).FindAllStringSubmatch(record.Body.String(), -1)
	if len(ids) < 2 {
		t.Fatalf("expected 2 file ids: %s", record.Body.String())
	}
	inID, ansID := ids[0][1], ids[1][1]

	// 引用 problem_file 文件的草稿保存成功。
	draft := fmt.Sprintf(`{"expectedVersion":0,"typeCode":"traditional","subtaskMode":false,"groups":[{"name":"default","cases":[{"type":"traditional","input":{"fileId":"%s"},"expectedOutput":{"fileId":"%s"}}]}],"reason":"tree refs"}`, inID, ansID)
	record = doJSON(t, s, http.MethodPut, "/problems/draft-pf/testdata/draft", ownerToken, draft)
	if record.Code != http.StatusOK {
		t.Fatalf("draft with problem-file refs must save: %d %s", record.Code, record.Body.String())
	}

	// 跨题引用仍然拒绝。
	other := fmt.Sprintf(`{"expectedVersion":1,"typeCode":"traditional","subtaskMode":false,"groups":[{"name":"default","cases":[{"type":"traditional","input":{"fileId":"%s"}}]}],"reason":"cross"}`, uuid.NewString())
	record = doJSON(t, s, http.MethodPut, "/problems/draft-pf/testdata/draft", ownerToken, other)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("cross-problem ref must 400: %d %s", record.Code, record.Body.String())
	}
}
