package judge

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

// scoredFixture builds a service + problem whose testdata has the given
// groups, submits once, and returns (service, owner, view, grouped case ids).
func scoredFixture(t *testing.T, problemType string, groups []problem.DraftGroup, typeConfig ...map[string]any) (*Service, uuid.UUID, SubmissionView, [][]string) {
	t.Helper()
	service, _, _, owner, _, _, _ := newJudgeFixture(t)
	slug := "scored-" + strings.ToLower(strings.ReplaceAll(uuid.NewString()[:8], "-", "a"))
	var config map[string]any
	if len(typeConfig) > 0 {
		config = typeConfig[0]
	}
	created, err := scoredProblems(t, service, owner, slug, problemType, groups, config)
	if err != nil {
		t.Fatal(err)
	}
	input := SubmissionInput{Actor: owner, ProblemSlug: slug, Language: "python/3", SourceText: "print(2)", IdempotencyKey: "scored-" + uuid.NewString()}
	if problemType == "output_only" {
		input.Language, input.SourceText = "", ""
		_, data, err := service.problems.PublishedInputs(owner, slug)
		if err != nil {
			t.Fatal(err)
		}
		names, _ := problem.OutputFiles(data)
		for _, name := range names {
			input.Answers = append(input.Answers, AnswerInput{Name: name, Data: []byte("42\n")})
		}
	}
	view, err := service.Create(context.Background(), input, nil)
	if err != nil {
		t.Fatal(err)
	}
	return service, owner, view, created
}

func scoredProblems(t *testing.T, service *Service, owner uuid.UUID, slug, problemType string, groups []problem.DraftGroup, typeConfig map[string]any) ([][]string, error) {
	t.Helper()
	store := service.problems.(*problem.Service)
	created, err := store.CreateProblem(owner, problem.ProblemInput{
		Slug: slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Scored " + slug}}, TypeCode: problemType,
		Languages:  append(problem.DefaultProblemLanguages(), problem.ProblemLanguage{Language: "python", Version: "3"}),
		TypeConfig: typeConfig, Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}},
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		return nil, err
	}
	if _, err := publishStatement(store, owner, slug, created.CurrentRevision.ID, "publish"); err != nil {
		return nil, err
	}
	result, err := publishDataset(store, owner, slug, datasetInput{
		TypeCode: problemType, SubtaskMode: len(groups) > 1, Groups: groups, Reason: "publish scored fixture",
	})
	if err != nil {
		return nil, err
	}
	publishedTestdata, err := store.TestDataRevision(owner, slug, result.PublishedRevisionID.String())
	if err != nil {
		return nil, err
	}
	var caseIDs [][]string
	for _, group := range publishedTestdata.Groups {
		var ids []string
		for _, testCase := range group.Cases {
			ids = append(ids, testCase.ID.String())
		}
		caseIDs = append(caseIDs, ids)
	}
	return caseIDs, nil
}

func evenGroup(name string, cases int, scoringType string) problem.DraftGroup {
	return typedGroup(name, cases, scoringType, "traditional")
}

func typedGroup(name string, cases int, scoringType, caseType string) problem.DraftGroup {
	group := problem.DraftGroup{Name: name, ScoringType: scoringType, Score: 100}
	for i := 0; i < cases; i++ {
		draftCase := problem.DraftCase{Type: caseType}
		switch caseType {
		case "traditional":
			draftCase.Input = problem.Asset{Text: "1"}
			draftCase.ExpectedOutput = problem.Asset{Text: "2\n"}
		case "output_only":
			draftCase.ExpectedOutput = problem.Asset{Text: "42\n"}
		}
		group.Cases = append(group.Cases, draftCase)
	}
	return group
}

// Acceptance 2: a 10-case, 100-point problem — AC exactly one case → that
// case scores 10 points; subtaskResults aggregates (sum and group_min).
func TestScoringSnapshotAndSubtaskAggregation(t *testing.T) {
	service, _, view, caseIDs := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 10, "")})
	all := caseIDs[0]

	// AC case #3 only; every other case wrong.
	caseResults := make([]CaseResult, 0, len(all))
	for i, caseID := range all {
		verdict, percent := "wrong_answer", 0.0
		if i == 2 {
			verdict, percent = "accepted", 100
		}
		caseResults = append(caseResults, CaseResult{
			JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
			CaseID: caseID, CaseNo: i + 1, Verdict: verdict, Score: percent,
			TimeMS: 5, PeakMemoryKB: 1024, Sandbox: "isolate",
		})
	}
	if err := service.ApplyResult(JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "wrong_answer", Score: 10, CaseCount: len(all),
		CaseResults: caseResults, TotalTimeMS: 50, PeakMemoryKB: 1024,
	}); err != nil {
		t.Fatal(err)
	}
	result, err := service.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	revision := result.CurrentRevision
	if revision.MaxScore == nil || *revision.MaxScore != 100 {
		t.Fatalf("revision maxScore: %v", revision.MaxScore)
	}
	if len(revision.CaseResults) != 10 {
		t.Fatalf("case count: %d", len(revision.CaseResults))
	}
	ac := revision.CaseResults[2]
	if ac.VerdictCode != "accepted" || ac.Score != 10 || ac.MaxScore == nil || *ac.MaxScore != 10 {
		t.Fatalf("AC case must earn 10 points: %+v", ac)
	}
	if ac.GroupName != "all" || ac.GroupOrdinal != 0 && ac.GroupOrdinal != 1 {
		t.Fatalf("group annotation missing: %+v", ac)
	}
	if revision.CaseResults[0].Score != 0 || revision.CaseResults[0].VerdictCode != "wrong_answer" {
		t.Fatalf("failed case shape: %+v", revision.CaseResults[0])
	}
	if len(revision.SubtaskResults) != 1 {
		t.Fatalf("subtask count: %d", len(revision.SubtaskResults))
	}
	subtask := revision.SubtaskResults[0]
	if subtask.Name != "all" || subtask.MaxScore != 100 || subtask.Score != 10 || subtask.VerdictCode != "wrong_answer" {
		t.Fatalf("sum aggregation: %+v", subtask)
	}

	// Two groups (5+5) with group_min on the second: one accepted case in
	// each group gives group A 20 (sum) and group B 0 (group_min).
	service2, _, view2, groups := scoredFixture(t, "traditional", []problem.DraftGroup{
		evenGroup("alpha", 5, "sum"), evenGroup("beta", 5, "group_min"),
	})
	var results []CaseResult
	caseNo := 0
	for _, ids := range groups {
		for _, caseID := range ids {
			caseNo++
			verdict, percent := "wrong_answer", 0.0
			if caseNo == 1 || caseNo == 6 { // first case of each group
				verdict, percent = "accepted", 100
			}
			results = append(results, CaseResult{
				JobID: view2.CurrentRevision.JobID.String(), RunID: view2.CurrentRevision.RunID,
				CaseID: caseID, CaseNo: caseNo, Verdict: verdict, Score: percent,
				TimeMS: 1, PeakMemoryKB: 512, Sandbox: "isolate",
			})
		}
	}
	if err := service2.ApplyResult(JobResult{
		JobID: view2.CurrentRevision.JobID.String(), RunID: view2.CurrentRevision.RunID, Attempt: 1,
		Verdict: "wrong_answer", Score: 20, CaseCount: len(results), CaseResults: results,
	}); err != nil {
		t.Fatal(err)
	}
	result2, err := service2.View(view2.UserID, view2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(result2.CurrentRevision.SubtaskResults) != 2 {
		t.Fatalf("two subtasks expected: %+v", result2.CurrentRevision.SubtaskResults)
	}
	alpha, beta := result2.CurrentRevision.SubtaskResults[0], result2.CurrentRevision.SubtaskResults[1]
	if alpha.Score != 20 || alpha.MaxScore != 100 || alpha.VerdictCode != "wrong_answer" {
		t.Fatalf("alpha sum aggregation (one AC case of five = 20 points): %+v", alpha)
	}
	if beta.Score != 0 || beta.MaxScore != 100 {
		t.Fatalf("beta group_min aggregation: %+v", beta)
	}
}

// Acceptance 1 + 3: artifacts per problem type with previews and download.
func TestCaseArtifactsByProblemType(t *testing.T) {
	service, _, view, caseIDs := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("g", 1, "")})
	caseID := caseIDs[0][0]
	longOutput := strings.Repeat("x", 3000)
	report := JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "wrong_answer", Score: 0, CaseCount: 1,
		CaseResults: []CaseResult{{
			JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
			CaseID: caseID, CaseNo: 1, Verdict: "wrong_answer",
			CheckerMessage: "output differs",
			TimeMS:         3, PeakMemoryKB: 512, Sandbox: "isolate",
		}},
	}
	setCaseArtifact(service, &report, view.UserID, view.ProblemSlug, 0, "output", longOutput)
	setCaseArtifact(service, &report, view.UserID, view.ProblemSlug, 0, "stderr", "boom")
	setCaseArtifact(service, &report, view.UserID, view.ProblemSlug, 0, "checkerOutput", "output differs")
	if err := service.ApplyResult(report); err != nil {
		t.Fatal(err)
	}
	result, err := service.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	artifacts := result.CurrentRevision.CaseResults[0].Artifacts
	if artifacts == nil || artifacts.Input == nil || artifacts.Answer == nil ||
		artifacts.Stderr == nil || artifacts.CheckerOutput == nil || artifacts.Output == nil {
		t.Fatalf("traditional artifacts incomplete: %+v", artifacts)
	}
	outputPreview := testCaseArtifact(t, service, result, caseID, "output")
	if artifacts.Output.Bytes != 3000 || artifacts.Output.FileID != uuid.Nil || outputPreview == nil || outputPreview.Preview != longOutput[:artifactPreviewLimit] || !outputPreview.Truncated {
		t.Fatalf("output preview/truncation: %+v", artifacts.Output)
	}
	if stderr := testCaseArtifact(t, service, result, caseID, "stderr"); stderr == nil || stderr.Preview != "boom" {
		t.Fatalf("stderr preview: %+v", artifacts.Stderr)
	}
	// Input/answer expose metadata only; their content still requires the original testdata download policy.
	if artifacts.Input.FileID == uuid.Nil || artifacts.Input.Preview != "" || artifacts.Input.Bytes != 1 || artifacts.Input.Truncated {
		t.Fatalf("input artifact preview: %+v", artifacts.Input)
	}
	if artifacts.Answer.FileID == uuid.Nil || artifacts.Answer.Preview != "" || artifacts.Answer.Bytes != 2 {
		t.Fatalf("answer artifact preview: %+v", artifacts.Answer)
	}
	// 完整内容的可见性下载走 HTTP /files/{id}/raw（domain_tiers_test 覆盖）。

	// Interactive: feed + output + stderr + checkerOutput, no input/answer.
	interactiveService, _, iview, icaseIDs := scoredFixture(t, "interactive", []problem.DraftGroup{typedGroup("g", 1, "", "interactive")}, map[string]any{"interactor": map[string]any{"text": "#include \"testlib.h\"\nint main(){}"}})
	ireport := JobResult{
		JobID: iview.CurrentRevision.JobID.String(), RunID: iview.CurrentRevision.RunID, Attempt: 1,
		Verdict: "accepted", Score: 100, CaseCount: 1,
		CaseResults: []CaseResult{{
			JobID: iview.CurrentRevision.JobID.String(), RunID: iview.CurrentRevision.RunID,
			CaseID: icaseIDs[0][0], CaseNo: 1, Verdict: "accepted",
			Message: "ok",
			TimeMS:  2, PeakMemoryKB: 256, Sandbox: "isolate",
		}},
	}
	setCaseArtifact(interactiveService, &ireport, iview.UserID, iview.ProblemSlug, 0, "feed", "> 3 4")
	setCaseArtifact(interactiveService, &ireport, iview.UserID, iview.ProblemSlug, 0, "output", "< 7")
	setCaseArtifact(interactiveService, &ireport, iview.UserID, iview.ProblemSlug, 0, "stderr", "")
	setCaseArtifact(interactiveService, &ireport, iview.UserID, iview.ProblemSlug, 0, "checkerOutput", "")
	if err := interactiveService.ApplyResult(ireport); err != nil {
		t.Fatal(err)
	}
	iresult, _ := interactiveService.View(iview.UserID, iview.ID)
	iartifacts := iresult.CurrentRevision.CaseResults[0].Artifacts
	if feed := testCaseArtifact(t, interactiveService, iresult, icaseIDs[0][0], "feed"); feed == nil || feed.Preview != "> 3 4" || iartifacts.Output == nil ||
		iartifacts.Input != nil || iartifacts.Answer != nil {
		t.Fatalf("interactive artifacts: %+v", iartifacts)
	}

	// Output-only: answer + output + checkerOutput, nothing else.
	ooService, _, ooview, oocaseIDs := scoredFixture(t, "output_only", []problem.DraftGroup{typedGroup("g", 1, "", "output_only")})
	ooreport := JobResult{
		JobID: ooview.CurrentRevision.JobID.String(), RunID: ooview.CurrentRevision.RunID, Attempt: 1,
		Verdict: "accepted", Score: 100, CaseCount: 1,
		CaseResults: []CaseResult{{
			JobID: ooview.CurrentRevision.JobID.String(), RunID: ooview.CurrentRevision.RunID,
			CaseID: oocaseIDs[0][0], CaseNo: 1, Verdict: "accepted",
			Message: "matched",
			TimeMS:  0, PeakMemoryKB: 0, Sandbox: "isolate",
		}},
	}
	setCaseArtifact(ooService, &ooreport, ooview.UserID, ooview.ProblemSlug, 0, "output", "42\n")
	setCaseArtifact(ooService, &ooreport, ooview.UserID, ooview.ProblemSlug, 0, "checkerOutput", "")
	if err := ooService.ApplyResult(ooreport); err != nil {
		t.Fatal(err)
	}
	ooresult, _ := ooService.View(ooview.UserID, ooview.ID)
	ooartifacts := ooresult.CurrentRevision.CaseResults[0].Artifacts
	if ooartifacts.Answer == nil || ooartifacts.Answer.Preview != "" || ooartifacts.Answer.Bytes != 3 || ooartifacts.Answer.FileID == uuid.Nil || ooartifacts.Output == nil || testCaseArtifact(t, ooService, ooresult, oocaseIDs[0][0], "output").Preview != "42\n" ||
		ooartifacts.Input != nil || ooartifacts.Stderr != nil {
		t.Fatalf("output-only artifacts: %+v", ooartifacts)
	}
}

// Acceptance 4 + compile output + verdict normalisation.
func TestLegacyRevisionsAndCompileOutput(t *testing.T) {
	service, _, view, caseIDs := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("g", 1, "")})
	// Simulate a pre-contract revision: strip the snapshot and apply a
	// legacy worker report; the legacy shape must survive verbatim.
	service.mu.Lock()
	stored := service.items[view.ID]
	for i := range stored.revisions {
		stored.revisions[i].scoreMeta = nil
	}
	service.mu.Unlock()
	if err := service.ApplyResult(JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "time_limit", Score: 0, CaseCount: 1,
		CaseResults: []CaseResult{{
			JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
			CaseID: caseIDs[0][0], CaseNo: 1, Verdict: "time_limit",
			TimeMS: 1001, PeakMemoryKB: 512, Sandbox: "isolate",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	result, err := service.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	revision := result.CurrentRevision
	if revision.VerdictCode != "time_limit_exceeded" {
		t.Fatalf("legacy verdict normalisation: %q", revision.VerdictCode)
	}
	if revision.CaseResults[0].VerdictCode != "time_limit_exceeded" {
		t.Fatalf("case verdict normalisation: %q", revision.CaseResults[0].VerdictCode)
	}
	if revision.MaxScore != nil || revision.SubtaskResults != nil || revision.CaseResults[0].Artifacts != nil {
		t.Fatal("legacy revisions must keep the legacy shape (all new fields optional)")
	}
	if revision.CaseResults[0].Score != 0 || revision.CaseResults[0].MaxScore != nil {
		t.Fatalf("legacy case keeps percentage semantics: %+v", revision.CaseResults[0])
	}

	// Compile errors persist the compile log artifact; the deployed worker
	// reports it via the dedicated top-level compile_error field (dump shape).
	compileService, _, cview, compileCases := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("g", 1, "")})
	compileReport := JobResult{
		JobID: cview.CurrentRevision.JobID.String(), RunID: cview.CurrentRevision.RunID, Attempt: 1,
		Verdict: "compile_error", Score: 0, CaseCount: 1,
		CaseResults: []CaseResult{{
			JobID: cview.CurrentRevision.JobID.String(), RunID: cview.CurrentRevision.RunID,
			CaseID: compileCases[0][0], CaseNo: 1, Verdict: "compile_error", Message: "truncated case-level echo",
		}},
	}
	setCompileArtifact(compileService, &compileReport, cview.UserID, cview.ProblemSlug, "main.c: In function 'int main()':\nmain.c:1:1: error: expected ';' before 'return'")
	if err := compileService.ApplyResult(compileReport); err != nil {
		t.Fatal(err)
	}
	cresult, _ := compileService.View(cview.UserID, cview.ID)
	compile := cresult.CurrentRevision.CompileOutput
	if compile == nil || !strings.Contains(string(readTestArtifact(t, compileService, cview.UserID, cview.ProblemSlug, compile)), "error: expected ';'") || compile.FileID == uuid.Nil {
		t.Fatalf("compile output artifact must prefer the compile_error log: %+v", compile)
	}
	if cresult.CurrentRevision.VerdictCode != "compile_error" {
		t.Fatalf("compile verdict code: %q", cresult.CurrentRevision.VerdictCode)
	}
}

// Acceptance 5: SSE snapshots and /result share one shape.
func TestSSEAndResultShareShape(t *testing.T) {
	service, _, view, caseIDs := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("g", 2, "")})
	events, cancel, err := service.Subscribe(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := service.ApplyResult(JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "accepted", Score: 100, CaseCount: 2,
		CaseResults: []CaseResult{
			{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
				CaseID: caseIDs[0][0], CaseNo: 1, Verdict: "accepted", Score: 100,
				TimeMS: 1, PeakMemoryKB: 256, Sandbox: "isolate"},
			{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
				CaseID: caseIDs[0][1], CaseNo: 2, Verdict: "accepted", Score: 100,
				TimeMS: 1, PeakMemoryKB: 256, Sandbox: "isolate"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// /result carries the authorized result shape. SSE notifications are
	// invalidation signals; the stream handler re-reads View for its actor.
	viaResult, err := service.Result(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	revision := viaResult.CurrentRevision
	if revision.VerdictCode != "accepted" || revision.MaxScore == nil || *revision.MaxScore != 100 ||
		len(revision.SubtaskResults) != 1 || revision.SubtaskResults[0].Score != 100 ||
		revision.CaseResults[0].Artifacts == nil || revision.CaseResults[0].Score != 50 {
		t.Fatalf("result contract shape: %+v", revision)
	}
	// The terminal result invalidates the subscribed view exactly once.
	select {
	case event := <-events:
		if event.Type != "submission.updated" {
			t.Fatalf("unexpected SSE notification: %q", event.Type)
		}
	default:
		t.Fatal("expected the SSE broadcast to carry the updated view")
	}
}

// Multi-dependency gating: a group scores only when every dependency group
// is fully accepted; gated groups lose their accepted status so failures
// cascade (A fails → C (depends on A,B) gates → D (depends on C) gates).
func TestSubtaskDependencyGating(t *testing.T) {
	depGroup := func(name string, deps []string) problem.DraftGroup {
		return problem.DraftGroup{
			Name: name, ScoringType: "sum", Score: 25, DependencyGroupNames: deps,
			Cases: []problem.DraftCase{{
				Type:  "traditional",
				Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"},
			}},
		}
	}
	groups := []problem.DraftGroup{
		depGroup("A", nil),
		depGroup("B", nil),
		depGroup("C", []string{"A", "B"}),
		depGroup("D", []string{"C"}),
	}
	service, _, view, caseIDs := scoredFixture(t, "traditional", groups)

	apply := func(verdicts ...string) []SubtaskResult {
		t.Helper()
		runView, err := service.Create(context.Background(), SubmissionInput{Actor: view.UserID, ProblemSlug: view.ProblemSlug, Language: "python/3", SourceText: "print(2)", IdempotencyKey: uuid.NewString()}, nil)
		if err != nil {
			t.Fatal(err)
		}
		results := make([]CaseResult, 0, len(verdicts))
		for gi, verdict := range verdicts {
			percent := 0.0
			if verdict == "accepted" {
				percent = 100
			}
			results = append(results, CaseResult{
				JobID: runView.CurrentRevision.JobID.String(), RunID: runView.CurrentRevision.RunID,
				CaseID: caseIDs[gi][0], CaseNo: gi + 1, Verdict: verdict, Score: percent,
				TimeMS: 1, PeakMemoryKB: 8, Sandbox: "isolate",
			})
		}
		if err := service.ApplyResult(JobResult{
			JobID: runView.CurrentRevision.JobID.String(), RunID: runView.CurrentRevision.RunID, Attempt: 1,
			Verdict: "wrong_answer", Score: 25, CaseCount: len(results), CaseResults: results,
		}); err != nil {
			t.Fatal(err)
		}
		finished, err := service.View(runView.UserID, runView.ID)
		if err != nil {
			t.Fatal(err)
		}
		return finished.CurrentRevision.SubtaskResults
	}

	byName := func(results []SubtaskResult) map[string]SubtaskResult {
		out := map[string]SubtaskResult{}
		for _, result := range results {
			out[result.Name] = result
		}
		return out
	}

	// A accepted, B wrong, C and D fully correct: C gates on B, D cascades.
	gated := byName(apply("accepted", "wrong_answer", "accepted", "accepted"))
	if c := gated["C"]; c.Score != 0 || c.VerdictCode != "dependency_failed" {
		t.Fatalf("C must gate on B: %+v", c)
	}
	if d := gated["D"]; d.Score != 0 || d.VerdictCode != "dependency_failed" {
		t.Fatalf("D must cascade from gated C: %+v", d)
	}
	if a := gated["A"]; a.Score <= 0 || a.VerdictCode != "accepted" {
		t.Fatalf("A must keep its score: %+v", a)
	}
	if b := gated["B"]; b.Score != 0 || b.VerdictCode != "wrong_answer" {
		t.Fatalf("B keeps its own failure: %+v", b)
	}

	// All accepted: no gating anywhere.
	clear := byName(apply("accepted", "accepted", "accepted", "accepted"))
	for _, name := range []string{"A", "B", "C", "D"} {
		if result := clear[name]; result.VerdictCode != "accepted" || result.Score <= 0 {
			t.Fatalf("%s must score when dependencies hold: %+v", name, result)
		}
	}
}

// UKE (unknown error) is a terminal worker verdict: recognized, persisted
// as verdictCode "uke", and counted as a finished (done) submission.
func TestUKEVerdictRecognized(t *testing.T) {
	if code := VerdictCode("UKE"); code != "uke" {
		t.Fatalf("VerdictCode(UKE) = %q", code)
	}
	if code := VerdictCode("unknown_error"); code != "uke" {
		t.Fatalf("VerdictCode(unknown_error) = %q", code)
	}
	if !validVerdict("UKE") || !validVerdict("unknown_error") {
		t.Fatal("validVerdict must accept uke/unknown_error")
	}
	if statusFromVerdict("UKE") != SubmissionStatusDone {
		t.Fatalf("UKE must be terminal-done, got %v", statusFromVerdict("UKE"))
	}

	service, _, view, _ := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("g", 1, "")})
	if err := service.ApplyResult(JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "UKE", Score: 0, CaseCount: 0, Message: "job configuration invalid",
	}); err != nil {
		t.Fatalf("UKE result rejected: %v", err)
	}
	finished, err := service.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.CurrentRevision.Message != "job configuration invalid" || len(finished.CurrentRevision.CaseResults) != 0 || finished.CurrentRevision.VerdictCode != "uke" || finished.CurrentRevision.Status != SubmissionStatusDone {
		t.Fatalf("UKE not persisted: %+v", finished.CurrentRevision)
	}
}

// 循环依赖（SCC 缩点语义）：环内一点挂掉 → 整环 dependency_failed，
// 环外下游级联清零；全对则整环全得分。
func TestCyclicDependencySCCGating(t *testing.T) {
	depGroup := func(name string, deps []string) problem.DraftGroup {
		return problem.DraftGroup{
			Name: name, ScoringType: "sum", Score: 25, DependencyGroupNames: deps,
			Cases: []problem.DraftCase{{
				Type:  "traditional",
				Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"},
			}},
		}
	}
	groups := []problem.DraftGroup{
		depGroup("A", []string{"B"}), // A ↔ B 成环
		depGroup("B", []string{"A"}),
		depGroup("C", []string{"A"}), // 环外下游
	}
	service, _, view, caseIDs := scoredFixture(t, "traditional", groups)

	apply := func(verdicts ...string) map[string]SubtaskResult {
		t.Helper()
		runView, err := service.Create(context.Background(), SubmissionInput{Actor: view.UserID, ProblemSlug: view.ProblemSlug, Language: "python/3", SourceText: "print(2)", IdempotencyKey: uuid.NewString()}, nil)
		if err != nil {
			t.Fatal(err)
		}
		results := make([]CaseResult, 0, len(verdicts))
		for gi, verdict := range verdicts {
			percent := 0.0
			if verdict == "accepted" {
				percent = 100
			}
			results = append(results, CaseResult{
				JobID: runView.CurrentRevision.JobID.String(), RunID: runView.CurrentRevision.RunID,
				CaseID: caseIDs[gi][0], CaseNo: gi + 1, Verdict: verdict, Score: percent,
				TimeMS: 1, PeakMemoryKB: 8, Sandbox: "isolate",
			})
		}
		if err := service.ApplyResult(JobResult{
			JobID: runView.CurrentRevision.JobID.String(), RunID: runView.CurrentRevision.RunID, Attempt: 1,
			Verdict: "wrong_answer", Score: 0, CaseCount: len(results), CaseResults: results,
		}); err != nil {
			t.Fatal(err)
		}
		finished, err := service.View(runView.UserID, runView.ID)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]SubtaskResult{}
		for _, sub := range finished.CurrentRevision.SubtaskResults {
			out[sub.Name] = sub
		}
		return out
	}

	// B 挂掉：A（环友）与 C（下游）全部 dependency_failed、0 分。
	gated := apply("accepted", "wrong_answer", "accepted")
	for _, name := range []string{"A", "C"} {
		if s := gated[name]; s.Score != 0 || s.VerdictCode != "dependency_failed" {
			t.Fatalf("%s must be gated with the cycle: %+v", name, s)
		}
	}

	// 全对：环不受影响，全部得分。
	all := apply("accepted", "accepted", "accepted")
	for _, name := range []string{"A", "B", "C"} {
		if s := all[name]; s.Score != 25 || s.VerdictCode != "accepted" {
			t.Fatalf("%s must score freely: %+v", name, s)
		}
	}
}

// 无权重模型：组分为 subtask 总分。Sum 平均分摊（每点 = 组分/n），
// Min = 组分 × 最弱通过率；题目总分 = Σ 组分。
func TestSumAverageAndMinScoring(t *testing.T) {
	groups := []problem.DraftGroup{
		{Name: "A", Ordinal: 1, ScoringType: "sum", Score: 30, Cases: []problem.DraftCase{
			{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "ok"}},
			{Type: "traditional", Input: problem.Asset{Text: "3"}, ExpectedOutput: problem.Asset{Text: "ok"}},
		}},
		{Name: "B", Ordinal: 2, ScoringType: "group_min", Score: 70, Cases: []problem.DraftCase{
			{Type: "traditional", Input: problem.Asset{Text: "5"}, ExpectedOutput: problem.Asset{Text: "ok"}},
			{Type: "traditional", Input: problem.Asset{Text: "7"}, ExpectedOutput: problem.Asset{Text: "ok"}},
		}},
	}
	service, _, view, caseIDs := scoredFixture(t, "traditional", groups)
	verdicts := []string{"accepted", "wrong_answer", "accepted", "wrong_answer"}
	var results []CaseResult
	caseNo := 0
	for _, ids := range caseIDs {
		for _, caseID := range ids {
			verdict := verdicts[caseNo]
			results = append(results, CaseResult{
				JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
				CaseID: caseID, CaseNo: caseNo + 1, Verdict: verdict,
				Score:  map[string]float64{"accepted": 100}[verdict],
				TimeMS: 1, PeakMemoryKB: 8, Sandbox: "isolate",
			})
			caseNo++
		}
	}
	if err := service.ApplyResult(JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "wrong_answer", CaseCount: len(results), CaseResults: results,
	}); err != nil {
		t.Fatal(err)
	}
	finished, err := service.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	revision := finished.CurrentRevision
	if revision.MaxScore == nil || *revision.MaxScore != 100 {
		t.Fatalf("total max: %v", revision.MaxScore)
	}
	// A：Sum 平均 15/点，通过 1 点 → 15。
	if got := revision.SubtaskResults[0]; got.MaxScore != 30 || got.Score != 15 {
		t.Fatalf("sum subtask: %+v", got)
	}
	// B：Min，最弱点 wrong_answer（0%）→ 0 分。
	if got := revision.SubtaskResults[1]; got.MaxScore != 70 || got.Score != 0 {
		t.Fatalf("min subtask: %+v", got)
	}
	// Sum 组每点满分 15；Min 组每点满分记组分 70（points/max = worker 百分比）。
	caseMax := []float64{15, 15, 70, 70}
	for i, item := range revision.CaseResults {
		if item.MaxScore == nil || *item.MaxScore != caseMax[i] {
			t.Fatalf("case %d max: %+v", i, item.MaxScore)
		}
	}
}
