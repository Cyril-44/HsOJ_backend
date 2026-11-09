package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	auth0 "hsoj/internal/auth"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
)

// Tag dictionary + problem meta: reference-creates, normalization,
// full-replacement semantics, and the autocomplete endpoint.

// Problem stats and the caller's solve state materialize on list/detail.
func TestProblemStatsAndMyStatus(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "stats-owner@hsoj.local")
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "stats-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Stats"}}, TypeCode: "traditional",
		Languages: []problem.ProblemLanguage{{Language: "python", Version: "3"}},
		Grants:    []problem.GrantInput{{Subject: problem.SubjectDomain, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, ownerID, "stats-task", created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	if _, err := publishDataset(s.problemService, ownerID, "stats-task", datasetInput{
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
		Grants: []problem.GrantInput{{Subject: problem.SubjectDomain, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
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
	if err := s.auth.SetActive(firstID, false); err != nil {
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
				IsActive    *bool  `json:"isActive"`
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
	foundSuspended := false
	for _, item := range page.Data.Items {
		if item.IsActive == nil {
			t.Fatalf("account status missing from directory: %#v", item)
		}
		if item.ID == firstID.String() {
			foundSuspended = !*item.IsActive
		} else if !*item.IsActive {
			t.Fatalf("active account marked suspended: %#v", item)
		}
	}
	if !foundSuspended {
		t.Fatalf("suspended account status missing from directory: %#v", page.Data.Items)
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
			"grants":[{"subjectKind":"domain","subjectId":"00000000-0000-0000-0000-000000000000","permission":"view","effect":"allow"}],"timeLimitMs":1000,"memoryLimitKb":262144`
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

func TestAdminProblemBankManagement(t *testing.T) {
	s := fixServer(t)
	sinkBootstrapAdmin(t, s)
	adminID, adminToken := fixUser(t, s, "bankmanage-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	_, userToken := fixUser(t, s, "bankmanage-user@hsoj.local")
	created := doJSON(t, s, http.MethodPost, "/problem-banks", adminToken, `{"slug":"archive","displayName":"Archive","adapter":"builtin","reason":"initial bank"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create bank: %d %s", created.Code, created.Body.String())
	}
	var envelope struct {
		Data problem.Bank `json:"data"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	id := envelope.Data.ID.String()
	patchPath := "/admin/problem-banks/" + id
	if res := doJSON(t, s, http.MethodPatch, patchPath, userToken, `{"displayName":"Unauthorized","reason":"test"}`); res.Code != http.StatusForbidden {
		t.Fatalf("ordinary user must be rejected: %d %s", res.Code, res.Body.String())
	}
	if res := doJSON(t, s, http.MethodPatch, patchPath, adminToken, `{"displayName":"  Archive  2 ","isEnabled":false,"reason":"retire source bank"}`); res.Code != http.StatusOK {
		t.Fatalf("update bank: %d %s", res.Code, res.Body.String())
	} else if !strings.Contains(res.Body.String(), `"slug":"archive"`) || !strings.Contains(res.Body.String(), `"displayName":"Archive  2"`) || !strings.Contains(res.Body.String(), `"isEnabled":false`) {
		t.Fatalf("mutable update changed identity or failed normalization: %s", res.Body.String())
	}
	primary := s.problemService.Banks()[0]
	if res := doJSON(t, s, http.MethodPatch, "/admin/problem-banks/"+primary.ID.String(), adminToken, `{"isEnabled":false,"reason":"attempt primary disable"}`); res.Code != http.StatusBadRequest {
		t.Fatalf("primary bank disable must fail: %d %s", res.Code, res.Body.String())
	}
	list := doJSON(t, s, http.MethodGet, "/problem-banks", adminToken, "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"slug":"archive"`) || !strings.Contains(list.Body.String(), `"isEnabled":false`) {
		t.Fatalf("disabled bank should remain listed: %d %s", list.Code, list.Body.String())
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
		Grants: []problem.GrantInput{{Subject: problem.SubjectDomain, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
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
	if _, err := publishStatement(s.problemService, ownerID, "langpin-task", detail0.CurrentRevision.ID, "publish langpin fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err := publishDataset(s.problemService, ownerID, "langpin-task", datasetInput{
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
			Grants: []problem.GrantInput{{Subject: problem.SubjectDomain, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
			Languages: langs,
		}); err == nil {
			t.Fatalf("%s languages must be rejected", name)
		}
	}
}
