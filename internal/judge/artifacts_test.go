package judge

import (
	"context"
	"github.com/google/uuid"
	"hsoj/internal/problem"
	"strings"
	"testing"
)

func testCaseArtifact(t *testing.T, service *Service, view SubmissionView, caseID, kind string) *Artifact {
	t.Helper()
	files, err := service.CaseFiles(view.UserID, view.ID, view.CurrentRevision.ID, caseID)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file.Kind == kind {
			artifact := file.Artifact
			return &artifact
		}
	}
	return nil
}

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

func TestLegacyPerCaseArtifactReferencesAreIgnored(t *testing.T) {
	s, _, view, ids := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 1, "")})
	report := JobResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: "accepted", Score: 100, CaseCount: 1,
		CaseResults: []CaseResult{{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, CaseID: ids[0][0], CaseNo: 1, Verdict: "accepted", Score: 100}}}
	setCaseArtifact(s, &report, view.UserID, view.ProblemSlug, 0, "output", "exact worker bytes\n")
	report.CaseResults[0].OutputPreview = &CaseArtifactPreview{Preview: "exact worker bytes\n", Bytes: int64(len("exact worker bytes\n"))}
	if err := s.ApplyResult(report); err != nil {
		t.Fatalf("legacy per-case artifact reference blocked result: %v", err)
	}
	got, err := s.View(view.UserID, view.ID)
	if err != nil || got.CurrentRevision.CaseResults[0].Artifacts.Output == nil {
		t.Fatalf("preview metadata was not applied: %+v %v", got, err)
	}
	if got.CurrentRevision.CaseResults[0].Artifacts.Output.FileID != uuid.Nil || got.CurrentRevision.CaseResults[0].Artifacts.Output.Preview != "" {
		t.Fatal("legacy full artifact reference escaped in submission metadata")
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
	c := &report.CaseResults[0]
	c.StageAOutputPreview = &CaseArtifactPreview{Preview: "A transfer", Bytes: 9}
	c.OutputPreview = &CaseArtifactPreview{Preview: "B final", Bytes: 6}
	c.StderrPreview = &CaseArtifactPreview{Preview: "[A] diagnostic\n[B] diagnostic", Bytes: 30}
	c.CheckerOutputPreview = &CaseArtifactPreview{Preview: "accepted", Bytes: 8}
	if err := s.ApplyResult(report); err != nil {
		t.Fatal(err)
	}
	got, err := s.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := &Artifacts{
		StageAOutput:  testCaseArtifact(t, s, got, ids[0][0], "stageAOutput"),
		Output:        testCaseArtifact(t, s, got, ids[0][0], "output"),
		Feed:          testCaseArtifact(t, s, got, ids[0][0], "feed"),
		Stderr:        testCaseArtifact(t, s, got, ids[0][0], "stderr"),
		CheckerOutput: testCaseArtifact(t, s, got, ids[0][0], "checkerOutput"),
	}
	if a.Feed != nil || a.StageAOutput == nil || a.StageAOutput.Preview != "A transfer" || !a.StageAOutput.CaptureTruncated || a.Output == nil || a.Output.Preview != "B final" || a.Stderr == nil || a.CheckerOutput == nil {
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
func TestLargeResultPersistsOnlyIndependentBoundedPreviews(t *testing.T) {
	config := map[string]any{"interactor": map[string]any{"text": "int main(){}"}, "communication": map[string]any{"mode": "shared_source"}}
	s, _, view, ids := scoredFixture(t, "communication", []problem.DraftGroup{typedGroup("all", 2, "", "communication")}, config)
	output := strings.Repeat("x", 700_000) + "last byte"
	transfer := strings.Repeat("a", 1023) + "汉" + strings.Repeat("b", 100_000)
	report := JobResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: "accepted", Score: 100, CaseCount: 2}
	for i, id := range ids[0] {
		report.CaseResults = append(report.CaseResults, CaseResult{JobID: report.JobID, RunID: report.RunID, CaseID: id, CaseNo: i + 1, Verdict: "accepted", Score: 100})
		c := &report.CaseResults[i]
		c.OutputPreview = &CaseArtifactPreview{Preview: output[:artifactPreviewLimit], Bytes: int64(len(output)), Truncated: true}
		c.StageAOutputPreview = &CaseArtifactPreview{Preview: transfer, Bytes: int64(len(transfer)), Truncated: true}
		c.StderrPreview = &CaseArtifactPreview{Preview: strings.Repeat("e", artifactPreviewLimit), Bytes: 4000, Truncated: true}
		c.CheckerOutputPreview = &CaseArtifactPreview{Preview: strings.Repeat("c", artifactPreviewLimit), Bytes: 4000, Truncated: true}
	}
	if err := s.ApplyResult(report); err != nil {
		t.Fatal(err)
	}
	got, err := s.View(view.UserID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids[0] {
		for _, artifact := range []*Artifact{testCaseArtifact(t, s, got, id, "output"), testCaseArtifact(t, s, got, id, "stageAOutput"), testCaseArtifact(t, s, got, id, "stderr"), testCaseArtifact(t, s, got, id, "checkerOutput")} {
			if artifact == nil || artifact.FileID != uuid.Nil || len(artifact.Preview) > artifactPreviewLimit || !artifact.Truncated || artifact.Bytes <= int64(len(artifact.Preview)) {
				t.Fatalf("invalid preview-only artifact: %+v", artifact)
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
			report.CaseResults[0].OutputPreview = &CaseArtifactPreview{Preview: "reply", Bytes: 5}
			if mode == "shared_source" {
				report.CaseResults[0].StageAOutputPreview = &CaseArtifactPreview{Preview: "A reply", Bytes: 7}
			} else {
				report.CaseResults[0].FeedPreview = &CaseArtifactPreview{Preview: "prompt", Bytes: 6}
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
