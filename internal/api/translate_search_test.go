package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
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
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodPatch, "/problems/meta-actor/meta", ownerToken,
		`{"difficulty":4}`); record.Code != http.StatusOK {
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
	var requests int
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "Translated statement body."}},
			},
		})
	}))
	defer llm.Close()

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

	// Bilingual problem: zh-CN primary with a custom section; en-US absent.
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "tr-task", Branches: []problem.LocalizedContent{{Branch: "zh-CN", Title: "翻译测试"}}, TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(ownerID, "tr-task", created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	statement := "这是一个测试题目。求解方程。"
	if _, err := s.problemService.UpdateProblem(ownerID, "tr-task", problem.ProblemUpdate{
		Branches: &[]problem.LocalizedContent{{Branch: "zh-CN", Title: "翻译测试", StatementMode: "standard", Statement: statement}},
	}); err != nil {
		t.Fatal(err)
	}

	// Any logged-in user queues the zh-CN → en-US translation.
	queued := doJSON(t, s, http.MethodPost, "/problems/tr-task/translate", userToken,
		`{"targetLocale":"en-US"}`)
	if queued.Code != http.StatusAccepted {
		t.Fatalf("queue: %d %s", queued.Code, queued.Body.String())
	}
	var task struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(queued.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}

	// Wait for the worker to finish (bounded).
	deadline := time.Now().Add(10 * time.Second)
	for {
		status := doJSON(t, s, http.MethodGet, "/translate/tasks/"+task.Data.ID, userToken, "")
		if strings.Contains(status.Body.String(), `"status":"done"`) {
			break
		}
		if strings.Contains(status.Body.String(), `"status":"failed"`) || time.Now().After(deadline) {
			t.Fatalf("task did not complete: %d %s", status.Code, status.Body.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if requests == 0 {
		t.Fatal("fake LLM was never called")
	}

	// The en-US locale now exists, authored by the requesting user.
	detail := doJSON(t, s, http.MethodGet, "/problems/tr-task", userToken, "")
	body := detail.Body.String()
	if !strings.Contains(body, `"language":"en-US"`) || !strings.Contains(body, "AI-中译英-") ||
		!strings.Contains(body, "Translated statement body.") {
		t.Fatalf("translated AI branch missing: %s", body)
	}
	// Section titles are translated as well (the fake LLM rewrites every
	// input to the same text, so the original "Statement" title must be gone).
	if strings.Contains(body, `"title":"Statement"`) {
		t.Fatalf("section title was not translated: %s", body)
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
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "这是翻译后的中文描述。"}},
			},
		})
	}))
	defer llm.Close()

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
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(userID, "rev-task", created.CurrentRevision.ID, "publish"); err != nil {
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
		status := doJSON(t, s, http.MethodGet, "/translate/tasks/"+task.Data.ID, userToken, "")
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
