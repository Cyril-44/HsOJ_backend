package judge

import (
	"testing"
	"time"
)

func TestAdminTerminationResultShapeIsNarrow(t *testing.T) {
	started, finished := time.Now(), time.Now()
	result := JobResult{JobID: "00000000-0000-4000-8000-000000000001", RunID: "00000000-0000-4000-8000-000000000002", Attempt: 1,
		Verdict: "system_error", Message: "terminated by admin", StartedAt: &started, FinishedAt: &finished, CaseResults: []CaseResult{}}
	if !validJobResult(result, nil) {
		t.Fatal("canonical worker termination result rejected")
	}
	bad := result
	bad.Message = "worker failure"
	if validJobResult(bad, nil) {
		t.Fatal("ordinary case-free system error accepted")
	}
	bad = result
	bad.Score = 1
	if validJobResult(bad, nil) {
		t.Fatal("nonzero-score termination accepted")
	}
	bad = result
	bad.CompileFile = &ArtifactRef{ID: "artifact"}
	if validJobResult(bad, nil) {
		t.Fatal("termination with artifact accepted")
	}
}
