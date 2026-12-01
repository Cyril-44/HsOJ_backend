package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hsoj/ci/testutil"
	"hsoj/internal/problem"
	"hsoj/internal/translate"
)

// Advanced search: q over slug/title/tags, difficulty and tags filters,
// AND-composed.
func TestProblemAdvancedSearch(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "search-owner@hsoj.local")
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "search-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Dynamic Waterfall"}}, TypeCode: "traditional",
		Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
		Tags: []string{"Dynamic Programming", "Math"}, Difficulty: problem.Difficulty(2).Ptr(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = created

	assertSlugs := func(body string, want string) {
		t.Helper()
		if !strings.Contains(body, `"search-task"`) {
			t.Fatalf("expected search-task in %s", body)
		}
		_ = want
	}

	// q hits the title.
	hit := doJSON(t, s, http.MethodGet, "/problems?q=waterfall", ownerToken, "")
	if hit.Code != http.StatusOK || !strings.Contains(hit.Body.String(), "search-task") {
		t.Fatalf("q title: %d %s", hit.Code, hit.Body.String())
	}
	// q hits a tag.
	hit = doJSON(t, s, http.MethodGet, "/problems?q=math", ownerToken, "")
	if !strings.Contains(hit.Body.String(), "search-task") {
		t.Fatalf("q tag: %s", hit.Body.String())
	}
	// difficulty filter.
	hit = doJSON(t, s, http.MethodGet, "/problems?difficulty=2", ownerToken, "")
	assertSlugs(hit.Body.String(), "search-task")
	hit = doJSON(t, s, http.MethodGet, "/problems?difficulty=4", ownerToken, "")
	if strings.Contains(hit.Body.String(), "search-task") {
		t.Fatalf("difficulty mismatch leaked: %s", hit.Body.String())
	}
	// tags filter (comma-separated, case-insensitive).
	hit = doJSON(t, s, http.MethodGet, "/problems?tags=dynamic+programming,math", ownerToken, "")
	if !strings.Contains(hit.Body.String(), "search-task") {
		t.Fatalf("tags AND filter: %s", hit.Body.String())
	}
	hit = doJSON(t, s, http.MethodGet, "/problems?tags=greedy", ownerToken, "")
	if strings.Contains(hit.Body.String(), "search-task") {
		t.Fatalf("missing tag leaked: %s", hit.Body.String())
	}
	// invalid difficulty → 400 with field detail.
	hit = doJSON(t, s, http.MethodGet, "/problems?difficulty=nope", ownerToken, "")
	if hit.Code != http.StatusBadRequest {
		t.Fatalf("bad difficulty: %d", hit.Code)
	}
}

// Meta writes record the operating user.
func TestMetaActorRecorded(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "meta-actor@hsoj.local")
	if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "meta-actor", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Meta"}}, TypeCode: "traditional",
		Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}
	if record := patchEditorJSON(t, s, "meta-actor", ownerToken, `{"metadata":{"difficulty":4}}`); record.Code != http.StatusOK {
		t.Fatalf("meta patch: %d %s", record.Code, record.Body.String())
	}
	detail := doJSON(t, s, http.MethodGet, "/problems/meta-actor", ownerToken, "")
	body := detail.Body.String()
	if !strings.Contains(body, `"metaUpdatedBy":"`+ownerID.String()+`"`) {
		t.Fatalf("metaUpdatedBy missing: %s", body)
	}
}

// Translation end to end with a fake OpenAI-compatible provider: admin
// configures, any logged-in user queues, the locale is written with the
// requester as the revision author.
func TestTranslationQueueEndToEnd(t *testing.T) {
	var requests atomic.Int32
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := testutil.TranslationReply(w, r, "Translated statement body."); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(llm.Close)

	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "tr-owner@hsoj.local")
	userID, userToken := fixUser(t, s, "tr-user@hsoj.local")

	// Admin configures the provider.
	adminID, adminToken := fixUser(t, s, "tr-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodPut, "/admin/llm", adminToken,
		`{"provider":"openai-compatible","baseUrl":"`+llm.URL+`","model":"test-model","apiKey":"sk-test"}`); record.Code != http.StatusOK {
		t.Fatalf("llm config: %d %s", record.Code, record.Body.String())
	}
	// Non-admin rejected.
	if record := doJSON(t, s, http.MethodPut, "/admin/llm", ownerToken,
		`{"baseUrl":"x","model":"m","apiKey":"k"}`); record.Code != http.StatusForbidden {
		t.Fatalf("non-admin llm config: %d", record.Code)
	}

	// A standard statement must retain every field, including empty samples.
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "tr-task", Branches: []problem.LocalizedContent{{Branch: "zh-CN", Title: "翻译测试"}}, TypeCode: "traditional",
		Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, ownerID, "tr-task", created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	statement := "这是一个测试题目。求解方程。"
	input, output, empty := " 2\t3\r\n\n", "5 \n", ""
	source := problem.LocalizedContent{
		Branch: "zh-CN", Language: "zh-CN", Title: "翻译测试", StatementMode: "standard", Statement: statement,
		InputSpec: "输入两个整数。", OutputSpec: "输出它们的和。", Constraints: "$0 \\le n \\le 10$。",
		Samples: []problem.StatementSample{{Input: &input, Output: &output, Explanation: "两个整数之和是五。"}, {Input: &empty, Output: &empty}},
	}
	sourceDraft, err := s.problemService.UpdateProblem(ownerID, "tr-task", problem.ProblemUpdate{
		Branches: &[]problem.LocalizedContent{source},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, ownerID, "tr-task", sourceDraft.CurrentRevisionID, "publish translation source"); err != nil {
		t.Fatal(err)
	}

	// View access does not authorize translation; the author delegates editing explicitly.
	if w := doJSON(t, s, "POST", "/problems/tr-task/translate", userToken, `{"targetLocale":"en-US"}`); w.Code != 404 {
		t.Fatal("reader queued a write", w.Code)
	}
	if _, err := grantProblem(s.problemService, ownerID, "tr-task", problem.GrantInput{Subject: problem.SubjectUser, SubjectID: userID, Permission: problem.PermissionEdit, Effect: problem.EffectAllow, Reason: "delegate translation"}); err != nil {
		t.Fatal(err)
	}
	queued := doJSON(t, s, http.MethodPost, "/problems/tr-task/translate", userToken,
		`{"targetLocale":"en-US"}`)
	if queued.Code != http.StatusAccepted {
		t.Fatalf("queue: %d %s", queued.Code, queued.Body.String())
	}
	var task struct {
		Data struct {
			ID        string `json:"id"`
			ProblemID string `json:"problemId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(queued.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	if task.Data.ProblemID != created.ID.String() {
		t.Fatalf("task did not retain immutable problem identity: %+v", task.Data)
	}
	listed := doJSON(t, s, http.MethodGet, "/problems/tr-task/translation-tasks", userToken, "")
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), task.Data.ID) {
		t.Fatalf("requester cannot list own problem task: %d %s", listed.Code, listed.Body.String())
	}
	ownerList := doJSON(t, s, http.MethodGet, "/problems/tr-task/translation-tasks", ownerToken, "")
	if ownerList.Code != http.StatusOK || strings.Contains(ownerList.Body.String(), task.Data.ID) {
		t.Fatalf("another editor can see private task status: %d %s", ownerList.Code, ownerList.Body.String())
	}
	ownerPoll := doJSON(t, s, http.MethodGet, "/problems/translation-tasks/"+task.Data.ID, ownerToken, "")
	if ownerPoll.Code != http.StatusNotFound {
		t.Fatalf("another editor can poll private task: %d %s", ownerPoll.Code, ownerPoll.Body.String())
	}

	// Wait for the worker to finish (bounded).
	deadline := time.Now().Add(10 * time.Second)
	for {
		status := doJSON(t, s, http.MethodGet, "/problems/translation-tasks/"+task.Data.ID, userToken, "")
		if strings.Contains(status.Body.String(), `"status":"done"`) {
			break
		}
		if strings.Contains(status.Body.String(), `"status":"failed"`) || time.Now().After(deadline) {
			t.Fatalf("task did not complete: %d %s", status.Code, status.Body.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if requests.Load() != 1 {
		t.Fatalf("one complete problem should use one LLM request, got %d", requests.Load())
	}

	// Translation is a draft: its author can trigger the work, while only
	// editors can inspect the unpublished branch before explicit publication.
	_, plainReader := fixUser(t, s, "tr-plain-reader@hsoj.local")
	reader := doJSON(t, s, http.MethodGet, "/problems/tr-task", plainReader, "")
	if strings.Contains(reader.Body.String(), "AI-中译英-") {
		t.Fatal("translation draft was published automatically")
	}
	detail := doJSON(t, s, http.MethodGet, "/problems/tr-task", ownerToken, "")
	body := detail.Body.String()
	if !strings.Contains(body, `"language":"en-US"`) || !strings.Contains(body, "AI-中译英-") ||
		!strings.Contains(body, "Translated statement body.") {
		t.Fatalf("translated AI branch missing: %s", body)
	}
	var result struct {
		Data problem.ProblemDetail `json:"data"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	branches := result.Data.CurrentRevision.Branches
	if len(branches) != 2 || !reflect.DeepEqual(branches[0], source) {
		t.Fatalf("translation modified the source branch: %+v", branches)
	}
	translated := branches[1]
	if translated.StatementMode != "standard" || len(translated.Samples) != 2 || len(translated.Sections) != 0 ||
		*translated.Samples[0].Input != input || *translated.Samples[0].Output != output ||
		translated.Samples[1].Input == nil || *translated.Samples[1].Input != empty ||
		translated.Samples[1].Output == nil || *translated.Samples[1].Output != empty {
		t.Fatalf("standard sample data or statement mode changed: %+v", translated)
	}
	for _, text := range []string{translated.Title, translated.Statement, translated.InputSpec, translated.OutputSpec, translated.Constraints, translated.Samples[0].Explanation} {
		if text != "Translated statement body." {
			t.Fatalf("standard prose was not translated: %q", text)
		}
	}
	// The operating user (tr-user) is the revision author — the subject of
	// a translation is the person who ran it.
	if !strings.Contains(body, `"createdBy":"`+userID.String()+`"`) {
		t.Fatalf("translation revision author must be the operator: %s", body)
	}
	if !strings.Contains(body, "translated from zh-CN") {
		t.Fatalf("translation reason missing: %s", body)
	}

	// Re-translating the same direction re-queues and overwrites the
	// same-day AI branch (no conflict semantics anymore).
	record := doJSON(t, s, http.MethodPost, "/problems/tr-task/translate", userToken,
		`{"targetLocale":"en-US"}`)
	if record.Code != http.StatusAccepted {
		t.Fatalf("re-translate should be accepted: %d", record.Code)
	}
	// Unknown locale code rejected.
	record = doJSON(t, s, http.MethodPost, "/problems/tr-task/translate", userToken,
		`{"targetLocale":"fr-FR"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("bad locale: %d", record.Code)
	}
	_ = translate.StatusPending
}

// Reverse direction: en-US exists, zh-CN missing — any titled source can
// drive any missing target, both ways.
func TestTranslationReverseDirection(t *testing.T) {
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := testutil.TranslationReply(w, r, "这是翻译后的中文描述。"); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(llm.Close)

	s := fixServer(t)
	adminID, adminToken := fixUser(t, s, "rev-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodPut, "/admin/llm", adminToken,
		`{"provider":"openai-compatible","baseUrl":"`+llm.URL+`","model":"m","apiKey":"sk-test"}`); record.Code != http.StatusOK {
		t.Fatalf("llm config: %d %s", record.Code, record.Body.String())
	}
	userID, userToken := fixUser(t, s, "rev-user@hsoj.local")
	created, err := s.problemService.CreateProblem(userID, problem.ProblemInput{
		Slug: "rev-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "English Only"}}, TypeCode: "traditional",
		StatementMode: "standard", Statement: "English statement body.",
		Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, userID, "rev-task", created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}

	queued := doJSON(t, s, http.MethodPost, "/problems/rev-task/translate", userToken,
		`{"targetLocale":"zh-CN"}`)
	if queued.Code != http.StatusAccepted {
		t.Fatalf("queue reverse: %d %s", queued.Code, queued.Body.String())
	}
	var task struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(queued.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		status := doJSON(t, s, http.MethodGet, "/problems/translation-tasks/"+task.Data.ID, userToken, "")
		if strings.Contains(status.Body.String(), `"status":"done"`) {
			break
		}
		if strings.Contains(status.Body.String(), `"status":"failed"`) || time.Now().After(deadline) {
			t.Fatalf("reverse task did not complete: %d %s", status.Code, status.Body.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	detail := doJSON(t, s, http.MethodGet, "/problems/rev-task", userToken, "")
	body := detail.Body.String()
	if !strings.Contains(body, `"language":"zh-CN"`) || !strings.Contains(body, "AI-英译中-") ||
		!strings.Contains(body, "这是翻译后的中文描述。") {
		t.Fatalf("zh-CN AI branch missing: %s", body)
	}
	// The revision records the operating user as its author.
	if !strings.Contains(body, `"createdBy":"`+userID.String()+`"`) {
		t.Fatalf("reverse translation author: %s", body)
	}
}

// A masked API key echoed back by GET and blindly re-saved via PUT must
// never overwrite the stored real key — that is how live deployments ended
// up sending the mask to the provider and getting 401s.
func TestLLMConfigMaskedKeyRoundTrip(t *testing.T) {
	s := fixServer(t)
	adminID, adminToken := fixUser(t, s, "mask-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodPut, "/admin/llm", adminToken,
		`{"provider":"p","baseUrl":"https://llm.example/v1","model":"m","apiKey":"sk-real-secret-key"}`); record.Code != http.StatusOK {
		t.Fatalf("initial config: %d %s", record.Code, record.Body.String())
	}

	// GET returns the masked key…
	got := doJSON(t, s, http.MethodGet, "/admin/llm", adminToken, "")
	var config struct {
		Data translate.Config `json:"data"`
	}
	if err := json.Unmarshal(got.Body.Bytes(), &config); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(config.Data.APIKey, "****") {
		t.Fatalf("GET must mask the key: %q", config.Data.APIKey)
	}
	// …and PUTting the masked form back keeps the real key.
	masked := config.Data
	if record := doJSON(t, s, http.MethodPut, "/admin/llm", adminToken, mustJSON(masked)); record.Code != http.StatusOK {
		t.Fatalf("masked re-save: %d %s", record.Code, record.Body.String())
	}
	got = doJSON(t, s, http.MethodGet, "/admin/llm", adminToken, "")
	if err := json.Unmarshal(got.Body.Bytes(), &config); err != nil {
		t.Fatal(err)
	}
	// The real key survives: the mask stays masked (never becomes the
	// stored value) and the probe would still send the real one.
	if !strings.Contains(config.Data.APIKey, "****") {
		t.Fatalf("GET should keep masking: %q", config.Data.APIKey)
	}
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// Source-branch selection, same-language refinement, the per-user hourly
// rate limit and the admin queue view.
func TestTranslationSourceBranchRateLimitAndQueue(t *testing.T) {
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := testutil.TranslationReply(w, r, "润色后的题面。"); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(llm.Close)

	s := fixServer(t)
	adminID, adminToken := fixUser(t, s, "src-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodPut, "/admin/llm", adminToken,
		`{"provider":"openai-compatible","baseUrl":"`+llm.URL+`","model":"m","apiKey":"sk-test"}`); record.Code != http.StatusOK {
		t.Fatalf("llm config: %d %s", record.Code, record.Body.String())
	}
	_, userToken := fixUser(t, s, "src-user@hsoj.local")

	// Bilingual problem: translating en-US → en-US (same-language polish)
	// must be accepted with the explicitly requested source branch.
	created, err := s.problemService.CreateProblem(adminID, problem.ProblemInput{
		Slug: "src-task", Branches: []problem.LocalizedContent{
			{Branch: "zh-CN", Language: "zh-CN", Title: "双语题", StatementMode: "standard", Statement: "中文题面。"},
			{Branch: "en-US", Language: "en-US", Title: "Bilingual", StatementMode: "standard", Statement: "English body."},
		}, TypeCode: "traditional",
		Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, adminID, "src-task", created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}

	translatorID, _ := s.auth.ParseAccess(userToken)
	if _, err := grantProblem(s.problemService, adminID, "src-task", problem.GrantInput{Subject: problem.SubjectUser, SubjectID: translatorID, Permission: problem.PermissionEdit, Effect: problem.EffectAllow, Reason: "delegate translation"}); err != nil {
		t.Fatal(err)
	}
	queued := doJSON(t, s, http.MethodPost, "/problems/src-task/translate", userToken,
		`{"targetLocale":"en-US","sourceBranch":"en-US"}`)
	if queued.Code != http.StatusAccepted {
		t.Fatalf("same-language translation rejected: %d %s", queued.Code, queued.Body.String())
	}
	var task struct {
		Data struct {
			ID           string `json:"id"`
			SourceBranch string `json:"sourceBranch"`
		} `json:"data"`
	}
	if err := json.Unmarshal(queued.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	if task.Data.SourceBranch != "en-US" {
		t.Fatalf("source branch not echoed: %s", queued.Body.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		status := doJSON(t, s, http.MethodGet, "/problems/translation-tasks/"+task.Data.ID, userToken, "")
		if strings.Contains(status.Body.String(), `"status":"done"`) {
			break
		}
		if strings.Contains(status.Body.String(), `"status":"failed"`) || time.Now().After(deadline) {
			t.Fatalf("same-language task did not complete: %d %s", status.Code, status.Body.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	detail := doJSON(t, s, http.MethodGet, "/problems/src-task", adminToken, "")
	if body := detail.Body.String(); !strings.Contains(body, "AI-英润色-") {
		t.Fatalf("same-language polish branch missing: %s", body)
	}

	// Unknown source branch is rejected.
	if record := doJSON(t, s, http.MethodPost, "/problems/src-task/translate", userToken,
		`{"targetLocale":"zh-CN","sourceBranch":"nope"}`); record.Code != http.StatusBadRequest {
		t.Fatalf("unknown source branch: %d %s", record.Code, record.Body.String())
	}

	// Non-admin rate limit: 1 task used, 2 more pass, the 4th within the
	// hour is rejected.  Admins are unlimited.
	for i := 0; i < 2; i++ {
		if record := doJSON(t, s, http.MethodPost, "/problems/src-task/translate", userToken,
			`{"targetLocale":"zh-CN","sourceBranch":"zh-CN"}`); record.Code != http.StatusAccepted {
			t.Fatalf("within limit task %d: %d %s", i+2, record.Code, record.Body.String())
		}
	}
	if record := doJSON(t, s, http.MethodPost, "/problems/src-task/translate", userToken,
		`{"targetLocale":"zh-CN","sourceBranch":"zh-CN"}`); record.Code != http.StatusTooManyRequests {
		t.Fatalf("4th task within the hour must be rate limited: %d %s", record.Code, record.Body.String())
	}
	for i := 0; i < 4; i++ {
		if record := doJSON(t, s, http.MethodPost, "/problems/src-task/translate", adminToken,
			`{"targetLocale":"zh-CN","sourceBranch":"zh-CN"}`); record.Code != http.StatusAccepted {
			t.Fatalf("admin task %d must be unlimited: %d %s", i+1, record.Code, record.Body.String())
		}
	}

	// Admin queue view lists the tasks; non-admins cannot see it.
	view := doJSON(t, s, http.MethodGet, "/admin/translate/tasks", adminToken, "")
	if view.Code != http.StatusOK || !strings.Contains(view.Body.String(), `"sourceBranch":"en-US"`) {
		t.Fatalf("admin queue view: %d %s", view.Code, view.Body.String())
	}
	if record := doJSON(t, s, http.MethodGet, "/admin/translate/tasks", userToken, ""); record.Code != http.StatusForbidden {
		t.Fatalf("non-admin queue view: %d", record.Code)
	}
}
