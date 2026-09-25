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
	view, err := service.Create(context.Background(), SubmissionInput{
		Actor: owner, ProblemSlug: slug, Language: "python3",
		SourceText: "print(2)", IdempotencyKey: "scored-" + uuid.NewString(),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return service, owner, view, created
}

func scoredProblems(t *testing.T, service *Service, owner uuid.UUID, slug, problemType string, groups []problem.DraftGroup, typeConfig map[string]any) ([][]string, error) {
	t.Helper()
	store := service.problems.(interface {
		CreateProblem(uuid.UUID, problem.ProblemInput) (problem.ProblemDetail, error)
		PublishRevision(uuid.UUID, string, uuid.UUID, string) (problem.ProblemDetail, error)
		PublishTestdataDraft(uuid.UUID, string, problem.DraftInput) (problem.PublishResult, error)
		TestDataRevision(uuid.UUID, string, string) (problem.TestDataRevision, error)
	})
	created, err := store.CreateProblem(owner, problem.ProblemInput{
		Slug: slug, Locale: "en-US", Title: "Scored " + slug, TypeCode: problemType,
		TypeConfig: typeConfig, Visibility: problem.VisibilityPublic,
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		return nil, err
	}
	if _, err := store.PublishRevision(owner, slug, created.CurrentRevision.ID, "publish"); err != nil {
		return nil, err
	}
	result, err := store.PublishTestdataDraft(owner, slug, problem.DraftInput{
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
	group := problem.DraftGroup{Name: name, ScoringType: scoringType, ScoreWeight: 1}
	for i := 0; i < cases; i++ {
		draftCase := problem.DraftCase{Type: caseType, Weight: 1}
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
			CaseID: caseID, CaseNo: i + 1, Status: "done", Verdict: verdict, Score: percent,
			TimeMS: 5, MemoryKB: 1024, Sandbox: "isolate",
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
				CaseID: caseID, CaseNo: caseNo, Status: "done", Verdict: verdict, Score: percent,
				TimeMS: 1, MemoryKB: 512, Sandbox: "isolate",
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
	if alpha.Score != 10 || alpha.MaxScore != 50 || alpha.VerdictCode != "wrong_answer" {
		t.Fatalf("alpha sum aggregation (one AC case of five = 10 points): %+v", alpha)
	}
	if beta.Score != 0 || beta.MaxScore != 50 {
		t.Fatalf("beta group_min aggregation: %+v", beta)
	}
}

// Acceptance 1 + 3: artifacts per problem type with previews and download.
func TestCaseArtifactsByProblemType(t *testing.T) {
	service, _, view, caseIDs := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("g", 1, "")})
	caseID := caseIDs[0][0]
	longOutput := strings.Repeat("x", 3000)
	if err := service.ApplyResult(JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "wrong_answer", Score: 0, CaseCount: 1,
		CaseResults: []CaseResult{{
			JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
			CaseID: caseID, CaseNo: 1, Status: "done", Verdict: "wrong_answer",
			Output: longOutput, Stderr: "boom", Message: "output differs",
			TimeMS: 3, MemoryKB: 512, Sandbox: "isolate",
		}},
	}); err != nil {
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
	if artifacts.Output.Preview != longOutput[:1024] || !artifacts.Output.Truncated || artifacts.Output.Bytes != 3000 {
		t.Fatalf("output preview/truncation: %+v", artifacts.Output)
	}
	if artifacts.Stderr.Preview != "boom" || artifacts.Stderr.Truncated {
		t.Fatalf("stderr preview: %+v", artifacts.Stderr)
	}
	// Input/answer file references must carry previews read back from the
	// object store (fileId-backed since the draft workspace materializes
	// every test asset), plus true byte sizes.
	if artifacts.Input.FileID == uuid.Nil || artifacts.Input.Preview != "1" || artifacts.Input.Bytes != 1 || artifacts.Input.Truncated {
		t.Fatalf("input artifact preview: %+v", artifacts.Input)
	}
	if artifacts.Answer.FileID == uuid.Nil || artifacts.Answer.Preview != "2\n" || artifacts.Answer.Bytes != 2 {
		t.Fatalf("answer artifact preview: %+v", artifacts.Answer)
	}
	// Full content downloads through the visibility-checked store.
	content, err := service.ArtifactDownload(view.UserID, artifacts.Output.FileID)
	if err != nil || content != longOutput {
		t.Fatalf("artifact download: %q %v", content[:32], err)
	}
	stranger := uuid.New()
	if _, err := service.ArtifactDownload(stranger, artifacts.Output.FileID); err == nil {
		t.Fatal("closed-source artifact must not leak to strangers")
	}

	// Interactive: feed + output + stderr + checkerOutput, no input/answer.
	interactiveService, _, iview, icaseIDs := scoredFixture(t, "interactive", []problem.DraftGroup{typedGroup("g", 1, "", "interactive")}, map[string]any{"interactor": map[string]any{"text": "#include \"testlib.h\"\nint main(){}"}})
	if err := interactiveService.ApplyResult(JobResult{
		JobID: iview.CurrentRevision.JobID.String(), RunID: iview.CurrentRevision.RunID, Attempt: 1,
		Verdict: "accepted", Score: 100, CaseCount: 1,
		CaseResults: []CaseResult{{
			JobID: iview.CurrentRevision.JobID.String(), RunID: iview.CurrentRevision.RunID,
			CaseID: icaseIDs[0][0], CaseNo: 1, Status: "done", Verdict: "accepted",
			Feed: "> 3 4", Output: "< 7", Stderr: "", Message: "ok",
			TimeMS: 2, MemoryKB: 256, Sandbox: "isolate",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	iresult, _ := interactiveService.View(iview.UserID, iview.ID)
	iartifacts := iresult.CurrentRevision.CaseResults[0].Artifacts
	if iartifacts.Feed == nil || iartifacts.Feed.Preview != "> 3 4" || iartifacts.Output == nil ||
		iartifacts.Input != nil || iartifacts.Answer != nil {
		t.Fatalf("interactive artifacts: %+v", iartifacts)
	}

	// Output-only: answer + output + checkerOutput, nothing else.
	ooService, _, ooview, oocaseIDs := scoredFixture(t, "output_only", []problem.DraftGroup{typedGroup("g", 1, "", "output_only")})
	if err := ooService.ApplyResult(JobResult{
		JobID: ooview.CurrentRevision.JobID.String(), RunID: ooview.CurrentRevision.RunID, Attempt: 1,
		Verdict: "accepted", Score: 100, CaseCount: 1,
		CaseResults: []CaseResult{{
			JobID: ooview.CurrentRevision.JobID.String(), RunID: ooview.CurrentRevision.RunID,
			CaseID: oocaseIDs[0][0], CaseNo: 1, Status: "done", Verdict: "accepted",
			Output: "42\n", Message: "matched",
			TimeMS: 0, MemoryKB: 0, Sandbox: "isolate",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	ooresult, _ := ooService.View(ooview.UserID, ooview.ID)
	ooartifacts := ooresult.CurrentRevision.CaseResults[0].Artifacts
	if ooartifacts.Answer == nil || ooartifacts.Answer.Preview != "42\n" || ooartifacts.Answer.FileID == uuid.Nil || ooartifacts.Output == nil ||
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
			CaseID: caseIDs[0][0], CaseNo: 1, Status: "done", Verdict: "time_limit",
			TimeMS: 1001, MemoryKB: 512, Sandbox: "isolate",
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
	if err := compileService.ApplyResult(JobResult{
		JobID: cview.CurrentRevision.JobID.String(), RunID: cview.CurrentRevision.RunID, Attempt: 1,
		Verdict: "compile_error", Score: 0, CaseCount: 1,
		CompileError: "main.c: In function 'int main()':\nmain.c:1:1: error: expected ';' before 'return'",
		CaseResults: []CaseResult{{
			JobID: cview.CurrentRevision.JobID.String(), RunID: cview.CurrentRevision.RunID,
			CaseID: compileCases[0][0], CaseNo: 1, Verdict: "compile_error", Message: "truncated case-level echo",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	cresult, _ := compileService.View(cview.UserID, cview.ID)
	compile := cresult.CurrentRevision.CompileOutput
	if compile == nil || !strings.Contains(compile.Preview, "error: expected ';'") || compile.FileID == uuid.Nil {
		t.Fatalf("compile output artifact must prefer the compile_error log: %+v", compile)
	}
	if cresult.CurrentRevision.VerdictCode != "compile_error" {
		t.Fatalf("compile verdict code: %q", cresult.CurrentRevision.VerdictCode)
	}
}

// Acceptance 5: SSE snapshots and /result share one shape.
func TestSSEAndResultShareShape(t *testing.T) {
	service, _, view, caseIDs := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("g", 2, "")})
	if err := service.ApplyResult(JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "accepted", Score: 100, CaseCount: 2,
		CaseResults: []CaseResult{
			{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
				CaseID: caseIDs[0][0], CaseNo: 1, Status: "done", Verdict: "accepted", Score: 100,
				TimeMS: 1, MemoryKB: 256, Sandbox: "isolate"},
			{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
				CaseID: caseIDs[0][1], CaseNo: 2, Status: "done", Verdict: "accepted", Score: 100,
				TimeMS: 1, MemoryKB: 256, Sandbox: "isolate"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// /result and the SSE snapshot both route through View; assert the
	// result side carries the full contract shape and that a live event
	// (when buffered) carries the identical shape.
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
	events, cancel, err := service.Subscribe(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	// A fresh result broadcast re-enters through the same View path.
	if err := service.ApplyResult(JobResult{
		JobID: revision.JobID.String(), RunID: revision.RunID, Attempt: 1,
		Verdict: "accepted", Score: 100, CaseCount: 2,
		CaseResults: []CaseResult{
			{JobID: revision.JobID.String(), RunID: revision.RunID, CaseID: caseIDs[0][0], CaseNo: 1, Status: "done", Verdict: "accepted", Score: 100, TimeMS: 1, MemoryKB: 8},
			{JobID: revision.JobID.String(), RunID: revision.RunID, CaseID: caseIDs[0][1], CaseNo: 2, Status: "done", Verdict: "accepted", Score: 100, TimeMS: 1, MemoryKB: 8},
		},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		if event.Data.CurrentRevision.CaseResults[0].Artifacts == nil ||
			event.Data.CurrentRevision.MaxScore == nil {
			t.Fatal("SSE broadcast is not isomorphic to /result")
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
			Name: name, ScoringType: "sum", ScoreWeight: 10, DependencyGroupNames: deps,
			Cases: []problem.DraftCase{{
				Type: "traditional", Weight: 1,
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
		results := make([]CaseResult, 0, len(verdicts))
		for gi, verdict := range verdicts {
			percent := 0.0
			if verdict == "accepted" {
				percent = 100
			}
			results = append(results, CaseResult{
				JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
				CaseID: caseIDs[gi][0], CaseNo: gi + 1, Status: "done", Verdict: verdict, Score: percent,
				TimeMS: 1, MemoryKB: 8, Sandbox: "isolate",
			})
		}
		if err := service.ApplyResult(JobResult{
			JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
			Verdict: "wrong_answer", Score: 25, CaseCount: len(results), CaseResults: results,
		}); err != nil {
			t.Fatal(err)
		}
		finished, err := service.View(view.UserID, view.ID)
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

	service, _, view, caseIDs := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("g", 1, "")})
	if err := service.ApplyResult(JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "UKE", Score: 0, CaseCount: 1,
		CaseResults: []CaseResult{{
			JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
			CaseID: caseIDs[0][0], CaseNo: 1, Status: "done", Verdict: "UKE", Score: 0,
			TimeMS: 1, MemoryKB: 8, Sandbox: "isolate",
		}},
	}); err != nil {
		t.Fatalf("UKE result rejected: %v", err)
	}
	finished, err := service.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.CurrentRevision.VerdictCode != "uke" || finished.CurrentRevision.Status != SubmissionStatusDone {
		t.Fatalf("UKE not persisted: %+v", finished.CurrentRevision)
	}
}

// Direct testcase/subtask scores override the weight model: explicit case
// scores are exact points, a group score splits across unscored cases by
// weight, and the submission headline score/maxScore follow the snapshot
// total instead of assuming 100.
func TestExplicitScoreScoring(t *testing.T) {
	scored := func(score float64) problem.DraftCase {
		return problem.DraftCase{
			Type: "traditional", Weight: 1, Score: score,
			Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "ok"},
		}
	}
	plain := func() problem.DraftCase { return scored(0) }
	groups := []problem.DraftGroup{
		{Name: "A", Ordinal: 1, ScoringType: "sum", Score: 40, Cases: []problem.DraftCase{scored(15), scored(25)}},
		{Name: "B", Ordinal: 2, ScoringType: "group_min", Score: 60, Cases: []problem.DraftCase{plain(), plain(), plain()}},
	}
	service, _, view, caseIDs := scoredFixture(t, "traditional", groups)

	accept := func(caseID string, caseNo int, percent float64) CaseResult {
		return CaseResult{
			JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
			CaseID: caseID, CaseNo: caseNo, Status: "done", Verdict: "accepted", Score: percent,
			TimeMS: 1, MemoryKB: 8, Sandbox: "isolate",
		}
	}
	apply := func(casePercents ...float64) SubmissionView {
		t.Helper()
		results := make([]CaseResult, 0, len(casePercents))
		caseNo := 0
		for _, ids := range caseIDs {
			for _, caseID := range ids {
				caseNo++
				results = append(results, accept(caseID, caseNo, casePercents[caseNo-1]))
			}
		}
		if err := service.ApplyResult(JobResult{
			JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
			Verdict: "accepted", Score: 100, CaseCount: len(results), CaseResults: results,
		}); err != nil {
			t.Fatal(err)
		}
		finished, err := service.View(view.UserID, view.ID)
		if err != nil {
			t.Fatal(err)
		}
		return finished
	}

	// Full acceptance: A earns 15+25, B is all-or-nothing 60 → headline 100.
	full := apply(100, 100, 100, 100, 100)
	revision := full.CurrentRevision
	if revision.MaxScore == nil || *revision.MaxScore != 100 {
		t.Fatalf("maxScore must be Σ subtask scores: %v", revision.MaxScore)
	}
	if revision.Score != 100 {
		t.Fatalf("headline score must be Σ subtask points, got %v", revision.Score)
	}
	a, b := revision.SubtaskResults[0], revision.SubtaskResults[1]
	if a.MaxScore != 40 || a.Score != 40 || b.MaxScore != 60 || b.Score != 60 {
		t.Fatalf("subtask maxes/scores: A %+v B %+v", a, b)
	}
	if revision.CaseResults[0].Score != 15 || revision.CaseResults[1].Score != 25 {
		t.Fatalf("explicit case points: %+v %+v", revision.CaseResults[0], revision.CaseResults[1])
	}
	if revision.CaseResults[2].Score != 20 || revision.CaseResults[3].Score != 20 || revision.CaseResults[4].Score != 20 {
		t.Fatalf("group-split case points: %+v", revision.CaseResults[2:])
	}

	// Partial: A's first case only → 15 points headline; B's group_min
	// collapses to its weakest case (0).
	partial := apply(100, 0, 0, 50, 100)
	if partial.CurrentRevision.Score != 15 || partial.CurrentRevision.SubtaskResults[1].Score != 0 {
		t.Fatalf("partial aggregation: score=%v subtasks=%+v",
			partial.CurrentRevision.Score, partial.CurrentRevision.SubtaskResults)
	}
}

// Mixed mode: a directly scored group keeps its points while weight-only
// groups fill the remaining 100-point total by weight (100 − 40 = 60 here).
func TestMixedExplicitAndWeightScoring(t *testing.T) {
	groups := []problem.DraftGroup{
		{Name: "scored", Ordinal: 1, ScoringType: "sum", Score: 40, Cases: []problem.DraftCase{
			{Type: "traditional", Weight: 1, Score: 40, Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "ok"}},
		}},
		{Name: "weighted", Ordinal: 2, ScoringType: "sum", ScoreWeight: 1, Cases: []problem.DraftCase{
			{Type: "traditional", Weight: 1, Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "ok"}},
		}},
	}
	service, _, view, caseIDs := scoredFixture(t, "traditional", groups)
	var results []CaseResult
	caseNo := 0
	for _, ids := range caseIDs {
		for _, caseID := range ids {
			caseNo++
			results = append(results, CaseResult{
				JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
				CaseID: caseID, CaseNo: caseNo, Status: "done", Verdict: "accepted", Score: 100,
				TimeMS: 1, MemoryKB: 8, Sandbox: "isolate",
			})
		}
	}
	if err := service.ApplyResult(JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1,
		Verdict: "accepted", Score: 90, CaseCount: len(results), CaseResults: results,
	}); err != nil {
		t.Fatal(err)
	}
	finished, err := service.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	revision := finished.CurrentRevision
	if revision.MaxScore == nil || *revision.MaxScore != 100 || revision.Score != 100 {
		t.Fatalf("mixed total: max=%v score=%v", revision.MaxScore, revision.Score)
	}
	scored, weighted := revision.SubtaskResults[0], revision.SubtaskResults[1]
	if scored.MaxScore != 40 || weighted.MaxScore != 60 {
		t.Fatalf("mixed subtask maxes (weighted fills the remainder): %+v %+v", scored, weighted)
	}
}
