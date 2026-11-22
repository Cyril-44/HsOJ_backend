package judge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	"hsoj/internal/problem"
	"hsoj/internal/store"
)

func TestDependencyUsesRawPercentAtZeroWeightInProgressAndFinal(t *testing.T) {
	a, b := evenGroup("A", 1, "sum"), evenGroup("B", 1, "sum")
	b.DependencyGroupNames = []string{"A"}
	service, owner, view, ids := scoredFixture(t, "traditional", []problem.DraftGroup{a, b})
	revision := &service.items[view.ID].revisions[0]
	// Published groups currently require positive points. Simulate a pinned
	// snapshot with a zero-weight case to distinguish points from percentage.
	meta := revision.scoreMeta.Cases[ids[0][0]]
	meta.MaxScore = 0
	revision.scoreMeta.Cases[ids[0][0]] = meta
	revision.scoreMeta.Groups[0].MaxScore = 0
	revision.scoreMeta.TotalMax = 100

	event := JobProgress{JobID: revision.JobID.String(), RunID: revision.RunID, Attempt: 1, Phase: ProgressCaseFinished}
	apply := func(seq, index int, verdict string, score float64) SubmissionRevision {
		t.Helper()
		event.Case = &CaseProgress{CaseID: ids[index][0], CaseNo: index + 1, Verdict: verdict, Score: score}
		if err := service.ApplyProgress(fmt.Sprintf("1-%d", seq), event); err != nil {
			t.Fatal(err)
		}
		got, err := service.View(owner, view.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.CurrentRevision
	}
	withPending := apply(1, 1, "accepted", 100)
	if withPending.SubtaskResults[1].Score != 100 || withPending.CaseResults[0].Status != "queued" {
		t.Fatalf("unknown prerequisite gated a completed group: %+v", withPending.SubtaskResults)
	}
	withFull := apply(2, 0, "accepted", 100)
	if withFull.CaseResults[0].Score != 0 || withFull.SubtaskResults[1].Score != 100 {
		t.Fatalf("zero weight was treated as failure: %+v", withFull.SubtaskResults)
	}
	withPartial := apply(3, 0, "accepted", 75)
	if withPartial.CaseResults[0].Score != 0 || withPartial.SubtaskResults[1].VerdictCode != "dependency_failed" ||
		withPartial.SubtaskResults[1].Score != 0 {
		t.Fatalf("partial AC did not block its dependent: %+v", withPartial.SubtaskResults)
	}
	var persisted revisionRow
	for _, row := range service.databaseRows() {
		if row.Table == "judge.revisions" && row.ID == revision.ID.String() {
			value, err := store.DecodeRow[revisionRow](row)
			if err != nil {
				t.Fatal(err)
			}
			persisted = value
		}
	}
	if !persisted.PartialCases[ids[0][0]] {
		t.Fatal("progress persistence lost the non-full case")
	}
	if data, err := json.Marshal(withPartial); err != nil || bytes.Contains(data, []byte(`"partialCases"`)) {
		t.Fatalf("public progress exposed internal cutoff state or failed to encode: %v", err)
	}

	result := JobResult{JobID: event.JobID, RunID: event.RunID, Attempt: 1, CaseCount: 2, Verdict: "accepted", CaseResults: []CaseResult{
		{JobID: event.JobID, RunID: event.RunID, CaseID: ids[0][0], CaseNo: 1, Verdict: "accepted", Score: 75},
		{JobID: event.JobID, RunID: event.RunID, CaseID: ids[1][0], CaseNo: 2, Verdict: "skipped"},
	}}
	if err := service.ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	final, err := service.View(owner, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := final.CurrentRevision
	if got.CaseResults[1].Status != "done" || got.CaseResults[1].VerdictCode != "skipped" ||
		got.Progress.Completed != 2 || got.SubtaskResults[1].VerdictCode != "dependency_failed" ||
		got.Score != 0 || revision.partialCases != nil {
		t.Fatalf("invalid final cutoff result: %+v", got)
	}
}

func TestCutoffScoreEqualsFullRun(t *testing.T) {
	snapshot := &scoreSnapshot{
		Cases: map[string]scoreCaseMeta{
			"tail": {MaxScore: 40}, "failed": {MaxScore: 40}, "dependent": {MaxScore: 30},
			"transitive": {MaxScore: 20}, "independent": {MaxScore: 10},
		},
		Groups: []scoreGroupMeta{
			{Name: "min", ScoringType: "group_min", MaxScore: 40, CaseIDs: []string{"tail", "failed"}},
			{Name: "dep", MaxScore: 30, CaseIDs: []string{"dependent"}, DependencyNames: []string{"min"}},
			{Name: "trans", MaxScore: 20, CaseIDs: []string{"transitive"}, DependencyNames: []string{"dep"}},
			{Name: "ind", MaxScore: 10, CaseIDs: []string{"independent"}},
		},
	}
	for _, zeroVerdict := range []string{"wrong_answer", "accepted"} {
		t.Run(zeroVerdict, func(t *testing.T) {
			fullPoints := map[string]float64{"tail": 40, "dependent": 30, "transitive": 20, "independent": 10}
			fullVerdicts := map[string]string{"tail": "accepted", "failed": zeroVerdict, "dependent": "accepted", "transitive": "accepted", "independent": "accepted"}
			cutVerdicts := map[string]string{"tail": "skipped", "failed": zeroVerdict, "dependent": "skipped", "transitive": "skipped", "independent": "accepted"}
			partial := map[string]bool{"failed": zeroVerdict == "accepted"}
			full := aggregateSubtasks(snapshot, fullPoints, fullVerdicts, partial)
			cut := aggregateSubtasks(snapshot, map[string]float64{"independent": 10}, cutVerdicts, partial)
			wantVerdicts := []string{zeroVerdict, "dependency_failed", "dependency_failed", "accepted"}
			for i := range full {
				if full[i] != cut[i] || cut[i].VerdictCode != wantVerdicts[i] {
					t.Fatalf("group %d: full=%+v cutoff=%+v", i, full[i], cut[i])
				}
			}
		})
	}
}
