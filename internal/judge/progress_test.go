package judge

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestProgressSnapshotsOrderingIdentityAndRejudge(t *testing.T) {
	service, _, _, owner, _, cases, _ := newJudgeFixture(t)
	view, err := service.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "go", SourceText: "package main\nfunc main(){}"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	revision := view.CurrentRevision
	progress := JobProgress{JobID: revision.JobID.String(), RunID: revision.RunID, Attempt: 1, Phase: ProgressCompiling}
	apply := func(version string, event JobProgress) SubmissionRevision {
		t.Helper()
		if err := service.ApplyProgress(version, event); err != nil {
			t.Fatal(err)
		}
		view, err := service.View(owner, view.ID)
		if err != nil {
			t.Fatal(err)
		}
		return view.CurrentRevision
	}
	compiling := apply("10-1", progress)
	if compiling.Status != SubmissionStatusRunning || compiling.Progress.Total != 2 || compiling.CaseResults[0].Status != "queued" {
		t.Fatalf("missing compiling snapshot: %+v", compiling)
	}
	progress.Phase = ProgressCaseStarted
	progress.Case = &CaseProgress{CaseID: cases[0], CaseNo: 1}
	first := apply("10-2", progress)
	if first.CaseResults[0].Status != "running" || compiling.CaseResults[0].Status != "queued" {
		t.Fatal("snapshot was mutated in place")
	}
	progress.Case = &CaseProgress{CaseID: cases[1], CaseNo: 2}
	both := apply("10-3", progress)
	if both.CaseResults[0].Status != "running" || both.CaseResults[1].Status != "running" {
		t.Fatal("parallel cases were not visible")
	}
	progress.Phase = ProgressCaseFinished
	aTime, bTime := int64(1), int64(3)
	progress.Case = &CaseProgress{CaseID: cases[1], CaseNo: 2, Verdict: "accepted", Score: 100, TimeMS: 4, StageATimeMS: &aTime, StageBTimeMS: &bTime, MemoryKB: 1024}
	finished := apply("10-4", progress)
	if finished.Progress.Completed != 1 || finished.Score != 50 || finished.CaseResults[1].VerdictCode != "accepted" || finished.TotalTimeMS != 4 || finished.MaxTimeMS != 4 {
		t.Fatalf("case score/progress: %+v", finished)
	}
	if finished.CaseResults[1].StageATimeMS == nil || *finished.CaseResults[1].StageATimeMS != 1 || finished.CaseResults[1].StageBTimeMS == nil || *finished.CaseResults[1].StageBTimeMS != 3 {
		t.Fatal("progress dropped participant times")
	}
	replay := apply("10-4", progress)
	if replay.Progress.Completed != 1 {
		t.Fatal("replay counted twice")
	}
	progress.Phase = ProgressCaseStarted
	progress.Case = &CaseProgress{CaseID: cases[1], CaseNo: 2}
	late := apply("10-5", progress)
	if late.CaseResults[1].Status != "done" {
		t.Fatal("late start rewound a finished case")
	}
	stale := apply("9-100", JobProgress{JobID: progress.JobID, RunID: progress.RunID, Attempt: 1, Phase: ProgressCompiling})
	if stale.Progress.Completed != 1 || stale.Progress.Version != "10-5" {
		t.Fatal("out-of-order snapshot rewound progress")
	}
	for _, mutate := range []func(*JobProgress){
		func(p *JobProgress) { p.RunID = "other-run" },
		func(p *JobProgress) { p.Attempt = 2 },
		func(p *JobProgress) { p.Case = &CaseProgress{CaseID: cases[0], CaseNo: 2} },
		func(p *JobProgress) { p.Case = &CaseProgress{CaseID: cases[0], CaseNo: 3} },
	} {
		bad := progress
		mutate(&bad)
		if err := service.ApplyProgress("11-1", bad); !errors.Is(err, ErrInvalidSubmission) {
			t.Fatalf("mismatched progress accepted: %v", err)
		}
	}
	// A new compilation after worker handoff resets only this job's partial state.
	progress.Phase = ProgressCompiling
	progress.Case = nil
	reset := apply("12-0", progress)
	if reset.Progress.Completed != 0 || reset.CaseResults[1].Status != "queued" || reset.Score != 0 {
		t.Fatal("retry reused a previous partial result")
	}
	result := JobResult{JobID: progress.JobID, RunID: progress.RunID, Attempt: 1, CaseCount: 2, Verdict: "accepted", Score: 100, CaseResults: []CaseResult{
		{JobID: progress.JobID, RunID: progress.RunID, CaseID: cases[0], CaseNo: 1, Verdict: "accepted", Score: 100},
		{JobID: progress.JobID, RunID: progress.RunID, CaseID: cases[1], CaseNo: 2, Verdict: "accepted", Score: 100},
	}}
	if err := service.ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	terminal := apply("13-0", progress)
	if terminal.Status != SubmissionStatusDone || terminal.Progress.Phase != "finished" || terminal.Progress.Completed != 2 || terminal.Score != 100 {
		t.Fatal("late progress changed terminal result")
	}
	newer, err := service.Rejudge(context.Background(), owner, view.ID, "live rejudge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if current := apply("14-0", progress); current.ID != newer.CurrentRevision.ID || current.Status != SubmissionStatusQueued {
		t.Fatal("old run progress replaced the rejudge")
	}
	if compiling.Progress.Version != "10-1" || compiling.CaseResults[1].Status != "queued" {
		t.Fatal("previous snapshots changed after later writes")
	}
}

func TestProgressDecodeRejectsUnknownFieldsAndInvalidMetrics(t *testing.T) {
	event := JobProgress{JobID: "job", RunID: "run", Attempt: 1, Phase: ProgressCaseFinished, Case: &CaseProgress{CaseID: "case", CaseNo: 1, Verdict: "accepted", Score: 100}}
	raw, _ := json.Marshal(event)
	values := map[string]any{"schema_version": "3", "message_type": MessageTypeJobProgress, "payload": string(raw)}
	if _, err := DecodeProgress(values); err != nil {
		t.Fatal(err)
	}
	for _, payload := range []string{
		string(raw[:len(raw)-1]) + `,"input":"private bytes"}`,
		`{"job_id":"job","run_id":"run","attempt":1,"phase":"case_started","case":{"case_id":"case","case_no":1,"verdict":"accepted"}}`,
		`{"job_id":"job","run_id":"run","attempt":1,"phase":"case_finished","case":{"case_id":"case","case_no":1,"verdict":"accepted","score":101}}`,
	} {
		values["payload"] = payload
		if _, err := DecodeProgress(values); err == nil {
			t.Fatal("unbounded or unknown progress fields accepted")
		}
	}
	for _, pair := range [][2]string{{"11-0", "10-999"}, {"10-10", "10-9"}, {"18446744073709551614-1", "999-99"}} {
		if !newerProgress(pair[0], pair[1]) || newerProgress(pair[1], pair[0]) {
			t.Fatal("stream positions ordered lexicographically")
		}
	}
}
