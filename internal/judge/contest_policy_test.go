package judge

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

type contestPolicyFixture struct {
	manager uuid.UUID
	visible bool
}

func (*contestPolicyFixture) ContestPubliclyVisible(uuid.UUID) bool { return false }
func (p *contestPolicyFixture) ContestSubmissionAccess(actor, _ uuid.UUID, _ time.Time) (bool, bool, bool) {
	return actor == p.manager, p.visible || actor == p.manager, false
}

func TestContestResultsProjectEveryRevisionAndBlockRememberedFiles(t *testing.T) {
	s, owner, view, ids := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 1, "")})
	stored := s.items[view.ID]
	stored.ContestID = uuid.New()
	policy := &contestPolicyFixture{manager: uuid.New()}
	s.SetContestVisibilitySource(policy)
	result := JobResult{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: "wrong_answer", Score: 40, CaseCount: 1, TotalTimeMS: 42, PeakMemoryKB: 512, CompileError: "compiler information",
		CaseResults: []CaseResult{{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, CaseID: ids[0][0], CaseNo: 1, Verdict: "wrong_answer", Score: 40, TimeMS: 42, Output: "PRIVATE-OUTPUT", Stderr: "PRIVATE-STDERR", CheckerMessage: "PRIVATE-CHECKER", Message: "PRIVATE-MESSAGE"}}}
	if err := s.ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	// Seed a retained compiler artifact alongside judging data to verify the
	// compiler exception independently of testcase-file restrictions.
	stored.revisions[0].CompileOutput = s.storeArtifactLocked(view.ID, "compiler information")
	raw := stored.currentRevision()
	outputID := raw.CaseResults[0].Artifacts.Output.FileID
	compileID := raw.CompileOutput.FileID
	got, err := s.View(owner, view.ID)
	if err != nil || got.ResultVisibility != "compile_only" || got.CaseFilesAvailable || got.CanRejudge {
		t.Fatalf("contest policy: %+v %v", got, err)
	}
	for _, r := range append(got.Revisions, got.CurrentRevision) {
		encoded, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"score", "verdict", "verdictCode", "cases", "progress", "totalTimeMs", "peakMemoryKb", "subtaskResults", "finishedAt"} {
			if _, ok := fields[name]; ok {
				t.Fatalf("CSP revealed %s: %s", name, encoded)
			}
		}
		if r.CompileOutput == nil || r.CompileOutput.Preview != "compiler information" {
			t.Fatal("compiler information was hidden")
		}
	}
	if allowed, err := s.ArtifactDownloadAllowed(owner, outputID); err != nil || allowed {
		t.Fatal("remembered testcase output UUID was readable", err)
	}
	if allowed, err := s.ArtifactDownloadAllowed(owner, compileID); err != nil || !allowed {
		t.Fatal("compile log was not readable", err)
	}
	if _, err := s.CaseFiles(owner, view.ID, raw.ID, ids[0][0]); err != ErrSubmissionForbidden {
		t.Fatal("case file endpoint was available", err)
	}
	if _, err := s.View(uuid.New(), view.ID); err != ErrSubmissionForbidden {
		t.Fatal("other contestant read a private result", err)
	}
	policy.visible = true
	got, err = s.View(owner, view.ID)
	if err != nil || got.CurrentRevision.Score != 40 || len(got.CurrentRevision.CaseResults) != 1 || got.CurrentRevision.CaseResults[0].Artifacts != nil || got.CurrentRevision.CaseResults[0].CheckerMessage != "" {
		t.Fatalf("fully open/after contest projection: %+v %v", got, err)
	}
	if current := stored.currentRevision(); current.CaseResults[0].Artifacts.Output.Preview != "PRIVATE-OUTPUT" || current.CaseResults[0].CheckerMessage != "PRIVATE-CHECKER" || current.TotalTimeMS != 42 {
		t.Fatal("read projection rewrote original results")
	}
	manager, err := s.View(policy.manager, view.ID)
	if err != nil || !manager.CanRejudge || !manager.SourceAvailable || manager.CurrentRevision.CaseResults[0].Artifacts != nil {
		t.Fatal("manager policy or contest file restriction changed", err)
	}
}

// Compiled views remain byte-for-byte stable through every testcase and the
// terminal result. This also freezes updatedAt, not only the visible score.
func TestContestCompilationCheckpointHidesJudgingDuration(t *testing.T) {
	s, owner, view, ids := scoredFixture(t, "traditional", []problem.DraftGroup{evenGroup("all", 1, "")})
	s.items[view.ID].ContestID = uuid.New()
	s.SetContestVisibilitySource(&contestPolicyFixture{manager: uuid.New()})
	event := JobProgress{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Phase: ProgressCompiling}
	if err := s.ApplyProgress("100-1", event); err != nil {
		t.Fatal(err)
	}
	event.Phase = ProgressCompiled
	if err := s.ApplyProgress("100-2", event); err != nil {
		t.Fatal(err)
	}
	compiled, err := s.View(owner, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if compiled.CurrentRevision.CompilationStatus != "succeeded" || compiled.CurrentRevision.Status != SubmissionStatusDone || compiled.CurrentRevision.CompilationFinishedAt == nil {
		t.Fatalf("compile checkpoint not immediately visible: %+v", compiled)
	}
	before, _ := json.Marshal(compiled)
	event.Phase = ProgressCaseStarted
	event.Case = &CaseProgress{CaseID: ids[0][0], CaseNo: 1}
	if err := s.ApplyProgress("100-3", event); err != nil {
		t.Fatal(err)
	}
	event.Phase = ProgressCaseFinished
	event.Case.Verdict = "accepted"
	event.Case.Score = 100
	event.Case.TimeMS = 987
	if err := s.ApplyProgress("100-4", event); err != nil {
		t.Fatal(err)
	}
	during, _ := s.View(owner, view.ID)
	raw, _ := json.Marshal(during)
	if string(raw) != string(before) {
		t.Fatalf("testcase progress changed CSP view:\n%s\n%s", before, raw)
	}
	result := JobResult{JobID: event.JobID, RunID: event.RunID, Attempt: 1, Verdict: "accepted", CaseCount: 1, TotalTimeMS: 987, Score: 100, CaseResults: []CaseResult{{JobID: event.JobID, RunID: event.RunID, CaseID: ids[0][0], CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: 987}}}
	if err := s.ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	if len(s.ProblemStats()) != 0 || len(s.ProblemActorStatus(owner)) != 0 {
		t.Fatal("contest completion leaked via practice statistics")
	}
	final, _ := s.View(owner, view.ID)
	raw, _ = json.Marshal(final)
	if string(raw) != string(before) {
		t.Fatalf("terminal result revealed judging completion:\n%s\n%s", before, raw)
	}
}
