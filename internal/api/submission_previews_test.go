package api

import (
	"context"
	"encoding/json"
	"hsoj/internal/recaptcha"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
)

func TestSubmissionCasePreviewsAreBoundedAuthorizedAndReadOnly(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "case-preview-owner@example.com")
	_, viewerToken := fixUser(t, s, "case-preview-viewer@example.com")
	p, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		Slug: "case-preview", TypeCode: "traditional", Grants: []problem.GrantInput{{Subject: problem.SubjectDomain, Permission: problem.PermissionView, Effect: problem.EffectAllow}},
		Branches:  []problem.LocalizedContent{{Branch: "Default", Language: "en-US", Title: "Preview"}},
		Languages: []problem.ProblemLanguage{{Language: "python", Version: "3"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = publishStatement(s.problemService, owner, p.Slug, p.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	input := strings.Repeat("i", 1023) + "题" + strings.Repeat("tail", 1000)
	answer := strings.Repeat("a", 2048)
	publishTestdataFixture(t, s, owner, p.Slug, "traditional", []problem.DraftGroup{{Name: "all", ScoringType: "sum", Score: 100, Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: input}, ExpectedOutput: problem.Asset{Text: answer}}}}})
	var job judge.Job
	open := true
	view, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{Actor: owner, ProblemSlug: p.Slug, Language: "python/3", SourceText: "print(42)", OpenSource: &open, IdempotencyKey: "preview-fixture"}, func(_ context.Context, value judge.Job) error { job = value; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err = s.judgeService.ApplyResult(judge.JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, Verdict: "accepted", Score: 100, CaseCount: 1, CaseResults: []judge.CaseResult{{JobID: job.JobID, RunID: job.RunID, CaseID: job.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, Output: strings.Repeat("o", 4096)}}}); err != nil {
		t.Fatal(err)
	}
	path := "/submissions/" + view.ID.String() + "/revisions/" + view.CurrentRevisionID.String() + "/cases/" + job.Tests[0].CaseID + "/previews"
	read := func(access string) map[string]caseFilePreview {
		r := doJSON(t, s, http.MethodGet, path, access, "")
		if r.Code != http.StatusOK {
			t.Fatalf("preview: %d %s", r.Code, r.Body.String())
		}
		if !strings.Contains(r.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("preview was cacheable")
		}
		var response struct {
			Data struct {
				Artifacts map[string]caseFilePreview `json:"artifacts"`
			} `json:"data"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Data.Artifacts
	}
	result := read(token)
	for _, kind := range []string{"input", "answer", "output"} {
		a := result[kind]
		if a.Status != "ready" || a.Preview == nil || len(*a.Preview) > 1024 || !utf8.ValidString(*a.Preview) || !a.Truncated {
			t.Fatalf("%s preview invalid: %+v", kind, a)
		}
	}
	if len(*result["input"].Preview) != 1023 || result["input"].Bytes != int64(len(input)) || *result["answer"].Preview != strings.Repeat("a", 1024) {
		t.Fatal("preview byte boundary or full size changed")
	}
	denied := read(viewerToken)
	if denied["input"].Status != "forbidden" || denied["input"].Preview != nil || denied["answer"].Preview != nil || denied["output"].Status != "ready" {
		t.Fatal("open-source viewing granted testdata access")
	}
	stored, err := s.judgeService.View(owner, view.ID)
	if err != nil || stored.CurrentRevision.CaseResults[0].Artifacts.Input.Preview != "" {
		t.Fatal("preview mutated the persisted revision")
	}
	if r := doJSON(t, s, http.MethodGet, path, "", ""); r.Code != 401 {
		t.Fatal("anonymous preview allowed")
	}
	for _, bad := range []string{
		strings.Replace(path, view.CurrentRevisionID.String(), uuid.NewString(), 1),
		strings.Replace(path, job.Tests[0].CaseID, uuid.NewString(), 1),
	} {
		if r := doJSON(t, s, http.MethodGet, bad, token, ""); r.Code != 404 {
			t.Fatalf("unrelated case was accepted: %d", r.Code)
		}
	}
	if op := recaptcha.Match("GET", path); op == nil || op.Action != "file_read" {
		t.Fatal("preview lacks reusable read verification")
	}
}
