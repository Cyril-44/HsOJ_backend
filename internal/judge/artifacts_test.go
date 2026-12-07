package judge

import (
	"context"
	"github.com/google/uuid"
	"hsoj/internal/problem"
	"strings"
	"testing"
)

func TestErrorDiagnosticsAreNotCheckerArtifacts(t *testing.T) {
	for _, verdict := range []string{"compile_error", "system_error"} {
		t.Run(verdict, func(t *testing.T) {
			s, _, view, ids := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 1, "")})
			report := JobResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: verdict, CaseCount: 1, Message: "direct error", CaseResults: []CaseResult{{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, CaseID: ids[0][0], CaseNo: 1, Verdict: verdict, Message: "case error", CheckerMessage: "must not appear as checker"}}}
			if verdict == "compile_error" {
				store := s.artifactStore.(*fakeObjectStore).artifacts
				report.CompileFile = store.attach(&report, view.UserID, view.ProblemSlug, -1, "compileOutput", "compiler details")
			}
			if err := s.ApplyResult(report); err != nil {
				t.Fatal(err)
			}
			got, err := s.View(view.UserID, view.ID)
			if err != nil {
				t.Fatal(err)
			}
			c := got.CurrentRevision.CaseResults[0]
			if got.CurrentRevision.Message != "direct error" || c.Message != "case error" || c.CheckerMessage != "" || c.Artifacts.CheckerOutput != nil {
				t.Fatalf("diagnostics mixed into checker: %+v %+v", got.CurrentRevision, c)
			}
		})
	}
}

func TestArtifactPreparationTransientFailureCanRetry(t *testing.T) {
	s, _, view, ids := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 1, "")})
	report := JobResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: "accepted", Score: 100, CaseCount: 1,
		CaseResults: []CaseResult{{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, CaseID: ids[0][0], CaseNo: 1, Verdict: "accepted", Score: 100}}}
	setCaseArtifact(s, &report, view.UserID, view.ProblemSlug, 0, "output", "exact worker bytes\n")
	store := s.artifactStore.(*fakeObjectStore).artifacts
	store.failNextPrepare(report.CaseResults[0].OutputFile.ID)
	if err := s.ApplyResult(report); err == nil {
		t.Fatal("transient artifact-store failure was accepted")
	}
	if err := s.ApplyResult(report); err != nil {
		t.Fatalf("retry after transient artifact-store failure: %v", err)
	}
	got, err := s.View(view.UserID, view.ID)
	if err != nil || got.CurrentRevision.CaseResults[0].Artifacts.Output == nil {
		t.Fatalf("retried result was not applied: %+v %v", got, err)
	}
}

func TestOutputProjectionHidesRuntimeStderrEvenWithoutArtifactBundle(t *testing.T) {
	s, problems, identities, owner, _, _, _ := newJudgeFixture(t)
	viewer, _, err := identities.Register("artifact-viewer@example.com", "password1234", "Viewer")
	if err != nil {
		t.Fatal(err)
	}
	acl, err := problems.ACL(owner, "judge-task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := problems.BatchGrants(owner, "judge-task", problem.BatchGrantInput{ExpectedRevision: acl.RevisionNo, Subjects: []problem.GrantSubject{{Kind: problem.SubjectUser, ID: viewer.ID}}, Permissions: []problem.Permission{problem.PermissionView}, Effect: "allow", Reason: "grant viewer access"}); err != nil {
		t.Fatal(err)
	}
	view, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stored := s.items[view.ID]
	stored.Sharing.IsPublic = true
	stored.revisions[0].Verdict, stored.revisions[0].VerdictCode = "runtime_error", "runtime_error"
	stored.revisions[0].Message = "stderr copied to revision"
	stored.revisions[0].CaseResults = []CaseRecord{
		{CaseID: "with-artifacts", Verdict: "runtime_error", VerdictCode: "runtime_error", Message: "stderr copied to case", Artifacts: &Artifacts{Output: &Artifact{Preview: "secret"}, Stderr: &Artifact{Preview: "secret"}, Feed: &Artifact{Preview: "secret"}, StageAOutput: &Artifact{Preview: "secret"}, CheckerOutput: &Artifact{Preview: "diagnostic"}}},
		{CaseID: "without-artifacts", Verdict: "runtime_error", VerdictCode: "runtime_error", Message: "stderr copied without artifact bundle"},
	}
	projected, err := s.View(viewer.ID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if projected.CurrentRevision.Message != "" || len(projected.CurrentRevision.CaseResults) != 2 {
		t.Fatalf("revision stderr remained visible: %+v", projected.CurrentRevision)
	}
	for _, record := range projected.CurrentRevision.CaseResults {
		if record.Message != "" {
			t.Fatalf("runtime stderr message remained visible: %+v", record)
		}
		if record.Artifacts != nil && (record.Artifacts.Output != nil || record.Artifacts.Stderr != nil || record.Artifacts.Feed != nil || record.Artifacts.StageAOutput != nil || record.Artifacts.CheckerOutput == nil) {
			t.Fatalf("artifact projection hid diagnostics or exposed output: %+v", record.Artifacts)
		}
	}
	if stored.revisions[0].CaseResults[0].Artifacts.Output == nil || stored.revisions[0].CaseResults[1].Message == "" {
		t.Fatal("view projection mutated stored history")
	}
}

func TestColoredCompilerLogPreservesRawBytesAndBoundedPreview(t *testing.T) {
	s, _, view, ids := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 1, "")})
	log := "\x1b[1;31merror:\x1b[0m " + strings.Repeat("details\n", 1000)
	report := JobResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: "compile_error", CaseCount: 1,
		CaseResults: []CaseResult{{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, CaseID: ids[0][0], CaseNo: 1, Verdict: "compile_error", Message: "compiler failed"}}}
	report.CompileFile = s.artifactStore.(*fakeObjectStore).artifacts.attach(&report, view.UserID, view.ProblemSlug, -1, "compileOutput", log)
	if err := s.ApplyResult(report); err != nil {
		t.Fatal(err)
	}
	got, err := s.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	artifact := got.CurrentRevision.CompileOutput
	if artifact == nil || artifact.Bytes != int64(len(log)) || artifact.FileID == uuid.Nil {
		t.Fatal("compiler colour bytes or preview boundary changed")
	}
	full := readTestArtifact(t, s, view.UserID, view.ProblemSlug, artifact)
	if string(full) != log {
		t.Fatal("original compiler log was not retained")
	}
}
func TestCommunicationSixArtifactsAndCapturedPrefix(t *testing.T) {
	config := map[string]any{"interactor": map[string]any{"text": "int main(){}"}, "communication": map[string]any{"mode": "shared_source"}}
	s, _, view, ids := scoredFixture(t, "communication", []problem.DraftGroup{typedGroup("all", 1, "", "communication")}, config)
	report := JobResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: "accepted", Score: 100, CaseCount: 1, CaseResults: []CaseResult{{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, CaseID: ids[0][0], CaseNo: 1, Verdict: "accepted", Score: 100, CheckerMessage: "accepted", StageAOutputTruncated: true}}}
	store := s.artifactStore.(*fakeObjectStore).artifacts
	c := &report.CaseResults[0]
	c.StageAOutputFile = store.attach(&report, view.UserID, view.ProblemSlug, 0, "stageAOutput", "A transfer")
	c.OutputFile = store.attach(&report, view.UserID, view.ProblemSlug, 0, "output", "B final")
	c.StderrFile = store.attach(&report, view.UserID, view.ProblemSlug, 0, "stderr", "[A] diagnostic\n[B] diagnostic")
	c.CheckerOutputFile = store.attach(&report, view.UserID, view.ProblemSlug, 0, "checkerOutput", "accepted")
	if err := s.ApplyResult(report); err != nil {
		t.Fatal(err)
	}
	got, err := s.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := got.CurrentRevision.CaseResults[0].Artifacts
	if a.Feed != nil || a.StageAOutput == nil || string(readTestArtifact(t, s, view.UserID, view.ProblemSlug, a.StageAOutput)) != "A transfer" || !a.StageAOutput.CaptureTruncated || a.Output == nil || string(readTestArtifact(t, s, view.UserID, view.ProblemSlug, a.Output)) != "B final" || a.Stderr == nil || a.CheckerOutput == nil {
		t.Fatalf("communication artifacts: %+v", a)
	}
	if !validJobResult(JobResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: "uke", Message: "bad job"}, []string{ids[0][0]}) {
		t.Fatal("terminal UKE rejected")
	}
}

func TestInteractionRecordingFlagReachesPinnedJob(t *testing.T) {
	group := typedGroup("all", 1, "", "interactive")
	group.Cases[0].Config = map[string]any{"recordInteraction": false}
	config := map[string]any{"interactor": map[string]any{"text": "int main(){}"}}
	s, owner, view, _ := scoredFixture(t, "interactive", []problem.DraftGroup{group}, config)
	count := 0
	if _, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: view.ProblemSlug, Language: "python/3", SourceText: "print(42)", IdempotencyKey: "record-flag"}, func(_ context.Context, job Job) error {
		count++
		if len(job.Tests) != 1 || job.Tests[0].RecordInteraction == nil || *job.Tests[0].RecordInteraction {
			t.Fatal("recording flag was lost in job construction")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("jobs=%d", count)
	}
}

// Every file gets its own preview allowance; the full capture remains downloadable.
func TestLargeResultKeepsCompleteFilesAndIndependentPreviews(t *testing.T) {
	config := map[string]any{"interactor": map[string]any{"text": "int main(){}"}, "communication": map[string]any{"mode": "shared_source"}}
	s, _, view, ids := scoredFixture(t, "communication", []problem.DraftGroup{typedGroup("all", 2, "", "communication")}, config)
	output := strings.Repeat("x", 700_000) + "last byte"
	transfer := strings.Repeat("a", 1023) + "汉" + strings.Repeat("b", 100_000)
	report := JobResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: "accepted", Score: 100, CaseCount: 2}
	store := s.artifactStore.(*fakeObjectStore).artifacts
	for i, id := range ids[0] {
		report.CaseResults = append(report.CaseResults, CaseResult{JobID: report.JobID, RunID: report.RunID, CaseID: id, CaseNo: i + 1, Verdict: "accepted", Score: 100})
		c := &report.CaseResults[i]
		c.OutputFile = store.attach(&report, view.UserID, view.ProblemSlug, i, "output", output)
		c.StageAOutputFile = store.attach(&report, view.UserID, view.ProblemSlug, i, "stageAOutput", transfer)
		c.StderrFile = store.attach(&report, view.UserID, view.ProblemSlug, i, "stderr", strings.Repeat("e", 4000))
		c.CheckerOutputFile = store.attach(&report, view.UserID, view.ProblemSlug, i, "checkerOutput", strings.Repeat("c", 4000))
	}
	if err := s.ApplyResult(report); err != nil {
		t.Fatal(err)
	}
	got, err := s.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range got.CurrentRevision.CaseResults {
		for _, pair := range []struct {
			artifact *Artifact
			full     string
		}{{c.Artifacts.Output, output}, {c.Artifacts.StageAOutput, transfer}, {c.Artifacts.Stderr, strings.Repeat("e", 4000)}, {c.Artifacts.CheckerOutput, strings.Repeat("c", 4000)}} {
			a := pair.artifact
			if a == nil || a.CaptureTruncated || a.Bytes != int64(len(pair.full)) {
				t.Fatalf("invalid file preview: %+v", a)
			}
			full := readTestArtifact(t, s, view.UserID, view.ProblemSlug, a)
			if string(full) != pair.full {
				t.Fatal("persisted full file was truncated")
			}
		}
	}
}

func TestCommunicationParticipantTimesAndSingleRunArtifacts(t *testing.T) {
	for _, mode := range []string{"shared_source", "single_source"} {
		t.Run(mode, func(t *testing.T) {
			config := map[string]any{"interactor": map[string]any{"text": "int main(){}"}, "communication": map[string]any{"mode": mode}, "scoreMax": 100}
			service, _, view, ids := scoredFixture(t, "communication", []problem.DraftGroup{typedGroup("all", 1, "", "communication")}, config)
			a, b := int64(10), int64(20)
			c := CaseResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, CaseID: ids[0][0], CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: 30}
			if mode == "shared_source" {
				c.StageATimeMS, c.StageBTimeMS = &a, &b
			}
			report := JobResult{JobID: c.JobID, RunID: c.RunID, Attempt: 1, Verdict: "accepted", Score: 100, TotalTimeMS: 30, CaseCount: 1, CaseResults: []CaseResult{c}}
			store := service.artifactStore.(*fakeObjectStore).artifacts
			ref := store.attach(&report, view.UserID, view.ProblemSlug, 0, "output", "reply")
			report.CaseResults[0].OutputFile = ref
			if mode == "shared_source" {
				report.CaseResults[0].StageAOutputFile = store.attach(&report, view.UserID, view.ProblemSlug, 0, "stageAOutput", "A reply")
			} else {
				report.CaseResults[0].FeedFile = store.attach(&report, view.UserID, view.ProblemSlug, 0, "feed", "prompt")
			}
			if err := service.ApplyResult(report); err != nil {
				t.Fatal(err)
			}
			got, err := service.View(view.UserID, view.ID)
			if err != nil {
				t.Fatal(err)
			}
			record := got.CurrentRevision.CaseResults[0]
			if got.CurrentRevision.TotalTimeMS != 30 || got.CurrentRevision.MaxTimeMS != 30 {
				t.Fatal("summary lost A+B accounting")
			}
			if mode == "shared_source" {
				if record.StageATimeMS == nil || *record.StageATimeMS != 10 || record.StageBTimeMS == nil || *record.StageBTimeMS != 20 {
					t.Fatalf("participant times missing: %+v", record)
				}
			} else if record.StageATimeMS != nil || record.Artifacts.Feed == nil || record.Artifacts.StageAOutput != nil {
				t.Fatalf("single-run artifacts differ from ordinary interaction: %+v", record)
			}
		})
	}
}

func TestCommunicationJobUsesOnlyActiveInteractorAndScoreScale(t *testing.T) {
	for _, mode := range []string{"dual_source", "shared_source", "single_source"} {
		t.Run(mode, func(t *testing.T) {
			objects := newFakeObjectStore()
			materializer := newMaterializer(objects, uuid.New(), "communication")
			job := Job{ProblemType: "communication"}
			config := problem.JudgeConfig{Interactor: &problem.JudgeAsset{Text: new("active")}, ScoreMax: 100, Communication: &problem.JudgeCommunication{Mode: mode, Interactors: map[string]problem.JudgeAsset{"dual_source": {Text: new("private inactive")}, "shared_source": {Text: new("private inactive")}, "single_source": {Text: new("private inactive")}}}}
			if err := applyJobConfig(context.Background(), materializer, &job, config); err != nil {
				t.Fatal(err)
			}
			if job.Config.Judge == nil || job.Config.Judge.ScoreMax != 100 || job.Config.Interactor == nil || job.Config.Communication.Harness != nil {
				t.Fatalf("job config=%+v", job.Config)
			}
			if len(materializer.entries) != 1 {
				t.Fatal("inactive mode code entered the worker job")
			}
		})
	}
}
