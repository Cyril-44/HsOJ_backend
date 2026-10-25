package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	auth0 "hsoj/internal/auth"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
)

// Tag dictionary + problem meta: reference-creates, normalization,
// full-replacement semantics, and the autocomplete endpoint.
func TestTagsAndProblemMeta(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "meta-owner@hsoj.local")
	_, otherToken := fixUser(t, s, "meta-other@hsoj.local")

	// Create with tags + difficulty; names normalize (trim/collapse) and
	// dedupe case-insensitively.
	created := doJSON(t, s, http.MethodPost, "/problems", ownerToken, `{
		"slug":"meta-task","branches":[{"branch":"zh-CN","title":"元数据题"}],"typeCode":"traditional",
		"visibility":"public","timeLimitMs":1000,"memoryLimitKb":262144,
		"tags":["  动态  规划 ","动态规划","DP"],"difficulty":2
	}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	var parsed struct {
		Data struct {
			Tags       []string `json:"tags"`
			Difficulty int      `json:"difficulty"`
		} `json:"data"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	// Trim/collapse applies per name; the case-insensitive dedupe only
	// collapses exact-case-insensitive repeats.
	if len(parsed.Data.Tags) != 3 || parsed.Data.Tags[0] != "动态 规划" || parsed.Data.Tags[2] != "DP" {
		t.Fatalf("normalized tags: %#v", parsed.Data.Tags)
	}
	if parsed.Data.Difficulty != 2 {
		t.Fatalf("difficulty: %v", parsed.Data.Difficulty)
	}

	// Validation: over-limit count, empty name, bad difficulty.
	for name, body := range map[string]string{
		"too many tags":  `{"tags":["a","b","c","d","e","f","g","h","i","j","k","l","m","n","o","p","q"]}`,
		"empty tag":      `{"tags":["   "]}`,
		"long tag":       `{"tags":["` + strings.Repeat("x", 33) + `"]}`,
		"bad difficulty": `{"difficulty":-1}`,
		"empty body":     `{}`,
		"unknown field":  `{"topic":"x"}`,
	} {
		if record := doJSON(t, s, http.MethodPatch, "/problems/meta-task/meta", ownerToken, body); record.Code != http.StatusBadRequest {
			t.Fatalf("%s must 400: %d %s", name, record.Code, record.Body.String())
		}
	}

	// Full replacement: set both, then clear tags with difficulty kept.
	if record := doJSON(t, s, http.MethodPatch, "/problems/meta-task/meta", ownerToken,
		`{"tags":["greedy","math"],"difficulty":4}`); record.Code != http.StatusOK {
		t.Fatalf("meta update: %d %s", record.Code, record.Body.String())
	}
	if record := doJSON(t, s, http.MethodGet, "/problems/meta-task", ownerToken, ""); record.Code != http.StatusOK ||
		!strings.Contains(record.Body.String(), `"difficulty":4`) ||
		strings.Contains(record.Body.String(), "动态") {
		t.Fatalf("replacement failed: %s", record.Body.String())
	}
	if record := doJSON(t, s, http.MethodPatch, "/problems/meta-task/meta", ownerToken, `{"tags":[]}`); record.Code != http.StatusOK {
		t.Fatalf("tag clear: %d %s", record.Code, record.Body.String())
	}
	draft, err := s.problemService.Problem(ownerID, "meta-task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(ownerID, draft.Slug, draft.CurrentRevisionID, "publish metadata fixture"); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodGet, "/problems/meta-task", otherToken, ""); !strings.Contains(record.Body.String(), `"tags":[]`) {
		t.Fatalf("tags must read back empty after clearing: %s", record.Body.String())
	}

	// Non-editors cannot patch meta.
	if record := doJSON(t, s, http.MethodPatch, "/problems/meta-task/meta", otherToken, `{"difficulty":2}`); record.Code != http.StatusNotFound {
		t.Fatalf("non-editor meta patch: %d", record.Code)
	}

	// The autocomplete endpoint: usage counts and substring filter.
	if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "meta-task-2", Branches: []problem.LocalizedContent{{Branch: "zh-CN", Title: "元数据题 2"}}, TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
		Tags: []string{"dp", "math"},
	}); err != nil {
		t.Fatal(err)
	}
	record := doJSON(t, s, http.MethodGet, "/tags", ownerToken, "")
	if record.Code != http.StatusOK {
		t.Fatalf("tags: %d %s", record.Code, record.Body.String())
	}
	var tagList struct {
		Data struct {
			Items []struct {
				Name       string `json:"name"`
				UsageCount int64  `json:"usageCount"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &tagList); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int64{}
	for _, tag := range tagList.Data.Items {
		counts[tag.Name] = tag.UsageCount
	}
	// meta-task's tags were cleared above, so only meta-task-2 still
	// references dp and math; greedy's only referencer dropped to zero.
	// The dictionary's canonical spelling wins: "dp" (meta-task-2) resolves
	// to the earlier "DP" entry, so DP carries the usage count.
	if counts["math"] != 1 || counts["DP"] != 1 || counts["greedy"] != 0 {
		t.Fatalf("usage counts mismatch: math=%d DP=%d greedy=%d (%#v)",
			counts["math"], counts["DP"], counts["greedy"], counts)
	}
	// meta-task's cleared tags stay in the dictionary with zero usage.
	for _, name := range []string{"动态 规划", "动态规划"} {
		if counts[name] != 0 {
			t.Fatalf("cleared tag %q must have zero usage: %#v", name, counts)
		}
	}
	if len(tagList.Data.Items) == 0 || tagList.Data.Items[0].UsageCount < tagList.Data.Items[len(tagList.Data.Items)-1].UsageCount {
		t.Fatalf("usage ordering: %#v", tagList.Data.Items)
	}
	filtered := doJSON(t, s, http.MethodGet, "/tags?q=ma&limit=5", ownerToken, "")
	if filtered.Code != http.StatusOK || !strings.Contains(filtered.Body.String(), "math") || strings.Contains(filtered.Body.String(), "greedy") {
		t.Fatalf("tag filter: %s", filtered.Body.String())
	}
	// Anonymous access is rejected (login required, no captcha).
	anon := doJSON(t, s, http.MethodGet, "/tags", "", "")
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous tags: %d", anon.Code)
	}
}

// Problem stats and the caller's solve state materialize on list/detail.
func TestProblemStatsAndMyStatus(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "stats-owner@hsoj.local")
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "stats-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Stats"}}, TypeCode: "traditional",
		Languages:  []problem.ProblemLanguage{{Language: "python", Version: "3"}},
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(ownerID, "stats-task", created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishTestdataDraft(ownerID, "stats-task", problem.DraftInput{
		TypeCode: "traditional", SubtaskMode: false,
		Groups: []problem.DraftGroup{{
			Name: "g", ScoringType: "sum", Score: 100,
			Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}},
		}},
		Reason: "publish stats fixture",
	}); err != nil {
		t.Fatal(err)
	}

	// Two judged submissions: one accepted, one wrong; a queued one counts
	// toward neither.
	for _, verdict := range []string{"accepted", "wrong_answer", ""} {
		submit := doJSON(t, s, http.MethodPost, "/submissions", ownerToken,
			`{"problemSlug":"stats-task","language":"python/3","source":"print(2)","openSource":true}`)
		if submit.Code != http.StatusAccepted {
			t.Fatalf("submit: %d %s", submit.Code, submit.Body.String())
		}
		_ = submit
		if verdict == "" {
			continue
		}
		var queued struct {
			Data struct {
				CurrentRevision struct {
					JobID string `json:"jobId"`
					RunID string `json:"runId"`
					Cases []struct {
						CaseID string `json:"caseId"`
					} `json:"cases"`
				} `json:"currentRevision"`
			} `json:"data"`
		}
		if err := json.Unmarshal(submit.Body.Bytes(), &queued); err != nil {
			t.Fatal(err)
		}
		score := 0.0
		if verdict == "accepted" {
			score = 100
		}
		// Queued revisions do not expose per-case ids; derive them from the
		// published testdata (the same order the job materialized).
		published, err := s.problemService.LatestPublishedTestData(ownerID, "stats-task")
		if err != nil {
			t.Fatal(err)
		}
		caseID := published.Groups[0].Cases[0].ID.String()
		result := jobResultFor(queued.Data.CurrentRevision.JobID, queued.Data.CurrentRevision.RunID, 1, verdict, score)
		result.CaseResults[0].CaseID = caseID
		if err := s.judgeService.ApplyResult(result); err != nil {
			t.Fatal(err)
		}
	}

	detail := doJSON(t, s, http.MethodGet, "/problems/stats-task", ownerToken, "")
	if detail.Code != http.StatusOK {
		t.Fatalf("detail: %d %s", detail.Code, detail.Body.String())
	}
	body := detail.Body.String()
	for _, want := range []string{`"submissionCount":2`, `"acceptedCount":1`, `"myStatus":"solved"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("detail missing %s: %s", want, body)
		}
	}
	// The listing carries the same materialized fields.
	list := doJSON(t, s, http.MethodGet, "/problems", ownerToken, "")
	if !strings.Contains(list.Body.String(), `"submissionCount":2`) || !strings.Contains(list.Body.String(), `"myStatus":"solved"`) {
		t.Fatalf("listing stats missing: %s", list.Body.String())
	}
	// A problem the caller never submitted to omits myStatus.
	otherID, _ := fixUser(t, s, "stats-other@hsoj.local")
	if _, err := s.problemService.CreateProblem(otherID, problem.ProblemInput{
		Slug: "stats-quiet", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Quiet"}}, TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}
	quiet := doJSON(t, s, http.MethodGet, "/problems/stats-quiet", ownerToken, "")
	if strings.Contains(quiet.Body.String(), "myStatus") || strings.Contains(quiet.Body.String(), `"stats":`) {
		t.Fatalf("never-submitted problem must omit myStatus/stats: %s", quiet.Body.String())
	}
}

func jobResultFor(jobID, runID string, attempt int, verdict string, score float64) judge.JobResult {
	return judge.JobResult{
		JobID: jobID, RunID: runID, Attempt: attempt,
		Verdict: verdict, Score: score, CaseCount: 1, TotalTimeMS: 1, PeakMemoryKB: 8,
		CaseResults: []judge.CaseResult{{
			JobID: jobID, RunID: runID, CaseID: "case-1", CaseNo: 1,
			Verdict: verdict, Score: score, TimeMS: 1, PeakMemoryKB: 8, Sandbox: "isolate",
		}},
	}
}

// Public user directory: anonymous access, no email leakage, q filter,
// cursor pagination ordered by createdAt descending.
func TestPublicUserDirectory(t *testing.T) {
	s := fixServer(t)
	firstID, _ := fixUser(t, s, "dir-first@hsoj.local")
	_, secondToken := fixUser(t, s, "dir-second@hsoj.local")
	displayName, signature := "DirFirst", "go & rust"
	if _, err := s.auth.UpdateProfile(firstID, auth0.ProfileInput{
		DisplayName: &displayName, Signature: &signature, Reason: "directory fixture",
	}); err != nil {
		t.Fatal(err)
	}

	// Login is required (anonymous surface is the homepage only).
	anon := doJSON(t, s, http.MethodGet, "/users", "", "")
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous directory must 401: %d", anon.Code)
	}
	authed := doJSON(t, s, http.MethodGet, "/users", secondToken, "")
	if authed.Code != http.StatusOK {
		t.Fatalf("directory: %d %s", authed.Code, authed.Body.String())
	}
	body := authed.Body.String()
	if strings.Contains(body, "@hsoj.local") || strings.Contains(body, "email") {
		t.Fatalf("directory leaked account data: %s", body)
	}

	// Newest first.
	var page struct {
		Data struct {
			Items []struct {
				ID          string `json:"id"`
				DisplayName string `json:"displayName"`
				Signature   string `json:"signature"`
			} `json:"items"`
			NextCursor *string `json:"nextCursor"`
		} `json:"data"`
	}
	if err := json.Unmarshal(authed.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Data.Items) < 2 || page.Data.Items[0].DisplayName != "Fixer" {
		t.Fatalf("directory order: %#v", page.Data.Items)
	}

	// q filter on signature.
	filtered := doJSON(t, s, http.MethodGet, "/users?q=rust", secondToken, "")
	if filtered.Code != http.StatusOK || !strings.Contains(filtered.Body.String(), "DirFirst") || strings.Contains(filtered.Body.String(), "Fixer") {
		t.Fatalf("signature filter: %d %s", filtered.Code, filtered.Body.String())
	}

	// limit + cursor pagination.
	page1 := doJSON(t, s, http.MethodGet, "/users?limit=1", secondToken, "")
	var p1 struct {
		Data struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			NextCursor *string `json:"nextCursor"`
		} `json:"data"`
	}
	if err := json.Unmarshal(page1.Body.Bytes(), &p1); err != nil {
		t.Fatal(err)
	}
	if len(p1.Data.Items) != 1 || p1.Data.NextCursor == nil {
		t.Fatalf("paged directory: %s", page1.Body.String())
	}
	page2 := doJSON(t, s, http.MethodGet, "/users?limit=1&cursor="+*p1.Data.NextCursor, secondToken, "")
	if page2.Code != http.StatusOK || strings.Contains(page2.Body.String(), p1.Data.Items[0].ID) {
		t.Fatalf("second page repeats the first entry: %s", page2.Body.String())
	}
	_ = secondToken
}

// Problems can be filtered by their problem bank (e.g. the TopCoder
// archive bank); the importer pins bankId on every create.
func TestProblemBankFilter(t *testing.T) {
	s := fixServer(t)
	sinkBootstrapAdmin(t, s)
	adminID, adminToken := fixUser(t, s, "bankfilter-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	_, ownerToken := fixUser(t, s, "bankfilter-owner@hsoj.local")

	created := doJSON(t, s, http.MethodPost, "/problem-banks", adminToken,
		`{"slug":"topcoder","displayName":"TopCoder","kind":"local","adapter":"builtin"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create bank: %d %s", created.Code, created.Body.String())
	}
	var bank struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &bank); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ slug, bankID string }{
		{"banked-task", bank.Data.ID},
		{"loose-task", ""},
	} {
		body := `{"slug":"` + tc.slug + `","branches":[{"branch":"en-US","title":"` + tc.slug + `"}],"typeCode":"traditional",
			"visibility":"public","timeLimitMs":1000,"memoryLimitKb":262144`
		if tc.bankID != "" {
			body += `,"bankId":"` + tc.bankID + `"`
		}
		body += `}`
		if record := doJSON(t, s, http.MethodPost, "/problems", ownerToken, body); record.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", tc.slug, record.Code, record.Body.String())
		}
	}

	list := doJSON(t, s, http.MethodGet, "/problems?bankId="+bank.Data.ID, ownerToken, "")
	if list.Code != http.StatusOK {
		t.Fatalf("bankId list: %d %s", list.Code, list.Body.String())
	}
	body := list.Body.String()
	if !strings.Contains(body, "banked-task") || strings.Contains(body, "loose-task") {
		t.Fatalf("bankId filter: %s", body)
	}
	// Bad uuid → 400 with field detail.
	if record := doJSON(t, s, http.MethodGet, "/problems?bankId=nope", ownerToken, ""); record.Code != http.StatusBadRequest {
		t.Fatalf("invalid bankId: %d", record.Code)
	}
}

// Per-problem language pinning: entries with options/templates gate
// submissions, templates ride the detail view only, and bad entries are
// rejected at create time.
func TestProblemLanguagePinning(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "langpin-owner@hsoj.local")
	if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "langpin-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "LangPin"}}, TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
		Languages: []problem.ProblemLanguage{
			{Language: "cpp", Version: "17", Options: "-O2 -march=native", Template: "class X {};"},
			{Language: "java", Version: "17"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	detail := doJSON(t, s, http.MethodGet, "/problems/langpin-task", ownerToken, "")
	body := detail.Body.String()
	if !strings.Contains(body, `"template":"class X {};"`) || !strings.Contains(body, `-O2 -march=native`) {
		t.Fatalf("detail must carry template+options: %s", body)
	}
	list := doJSON(t, s, http.MethodGet, "/problems", ownerToken, "")
	listBody := list.Body.String()
	if strings.Contains(listBody, "class X {};") {
		t.Fatal("list leaked templates")
	}
	if !strings.Contains(listBody, `-O2 -march=native`) {
		t.Fatal("list lost options")
	}

	// Publish the problem revision, then test data, so submissions reach
	// the language gate.
	detail0, err := s.problemService.Problem(ownerID, "langpin-task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(ownerID, "langpin-task", detail0.CurrentRevision.ID, "publish langpin fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishTestdataDraft(ownerID, "langpin-task", problem.DraftInput{
		TypeCode: "traditional", SubtaskMode: false,
		Groups: []problem.DraftGroup{{
			Name: "g", ScoringType: "sum", Score: 100,
			Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}},
		}},
		Reason: "publish langpin fixture",
	}); err != nil {
		t.Fatal(err)
	}

	// Gating: pinned refs pass, unpinned refs are rejected outright.
	for lang, ok := range map[string]bool{"cpp/17": true, "java/17": true, "cpp/20": false, "python/3": false} {
		payload, _ := json.Marshal(map[string]string{
			"problemSlug": "langpin-task", "language": lang, "source": "int main(){}",
		})
		record := doJSON(t, s, http.MethodPost, "/submissions", ownerToken, string(payload))
		passed := record.Code == http.StatusAccepted
		if passed != ok {
			t.Fatalf("language %s: accepted=%v want %v (%d %s)", lang, passed, ok, record.Code, record.Body.String())
		}
	}

	// Invalid entries rejected at create: duplicate ref, bad options, unknown language.
	for name, langs := range map[string][]problem.ProblemLanguage{
		"duplicate":   {{Language: "cpp", Version: "17"}, {Language: "cpp", Version: "17"}},
		"bad options": {{Language: "cpp", Version: "17", Options: "-O2; rm -rf /"}},
		"unknown":     {{Language: "rust", Version: ""}},
	} {
		if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
			Slug: "langpin-bad-" + name, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Bad"}}, TypeCode: "traditional",
			Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
			Languages: langs,
		}); err == nil {
			t.Fatalf("%s languages must be rejected", name)
		}
	}
}

func TestProblemMetaPatchLanguages(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "meta-lang-owner@hsoj.local")
	mustCreateProblem(t, s, ownerID, "meta-lang", uuid.Nil, problem.VisibilityPublic, false)

	patch := func(body string) (int, []problem.ProblemLanguage) {
		request := httptest.NewRequest(http.MethodPatch, "/problems/meta-lang/meta", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+ownerToken)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		var response struct {
			Data struct {
				Languages []problem.ProblemLanguage `json:"languages"`
			} `json:"data"`
		}
		_ = json.Unmarshal(record.Body.Bytes(), &response)
		return record.Code, response.Data.Languages
	}

	// Full replacement with pinned C++17 + Python 3 (with options/template).
	code, langs := patch(`{"languages":[{"language":"cpp","version":"17","options":"-O2"},{"language":"python","version":"3","template":"print(1)"}]}`)
	if code != http.StatusOK || len(langs) != 2 || langs[0].Ref() != "cpp/17" || langs[0].Options != "-O2" || langs[1].Template != "print(1)" {
		t.Fatalf("pin languages: %d %v", code, langs)
	}

	// Unknown refs and bad options are rejected before any write.
	if code, _ = patch(`{"languages":[{"language":"rust","version":"1"}]}`); code != http.StatusBadRequest {
		t.Fatalf("unknown language: %d", code)
	}
	if code, _ = patch(`{"languages":[{"language":"cpp","version":"17","options":"; rm -rf"}]}`); code != http.StatusBadRequest {
		t.Fatalf("unsafe options: %d", code)
	}

	// Empty array disables submissions and IDE runs.
	if code, langs = patch(`{"languages":[]}`); code != http.StatusOK || len(langs) != 0 {
		t.Fatalf("clear languages: %d %v", code, langs)
	}
}
