package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

func TestSQLContestBatchTerminationAndSignalReplay(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated LIVE_DATABASE_URL required")
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	if (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || !strings.HasPrefix(database, "hsoj_ci_") {
		t.Skipf("refusing non-disposable database %q", database)
	}
	opened, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.DB.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	service, _, _, owner, _, _, _ := newJudgeFixture(t)
	if _, err = opened.DB.ExecContext(ctx, `INSERT INTO auth.users(id,email,password_hash,display_name) VALUES($1,$2,'fixture','Batch termination owner') ON CONFLICT(id) DO NOTHING`, owner, "batch-stop-owner-"+uuid.NewString()+"@example.test"); err != nil {
		t.Fatal(err)
	}
	outsider := uuid.New()
	if _, err = opened.DB.ExecContext(ctx, `INSERT INTO auth.users(id,email,password_hash,display_name) VALUES($1,$2,'fixture','Termination outsider') ON CONFLICT(id) DO NOTHING`, outsider, "batch-stop-"+uuid.NewString()+"@example.test"); err != nil {
		t.Fatal(err)
	}
	if err = service.UseDatabase(opened.DB); err != nil {
		t.Fatal(err)
	}
	contestID, batchID := uuid.New(), uuid.New()
	if _, err = opened.DB.ExecContext(ctx, `INSERT INTO contest.contests(parent_id,id,data) VALUES('',$1,'{"name":"termination fixture"}')`, contestID.String()); err != nil {
		t.Fatal(err)
	}
	finished, err := service.Create(ctx, SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := service.Create(ctx, SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(3)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	accepted := JobResult{JobID: finished.CurrentRevision.JobID.String(), RunID: finished.CurrentRevision.RunID, Attempt: finished.CurrentRevision.RevisionNo, Verdict: "accepted", Score: 100, CaseCount: len(finished.CurrentRevision.ExpectedCaseIDs)}
	for i, caseID := range finished.CurrentRevision.ExpectedCaseIDs {
		accepted.CaseResults = append(accepted.CaseResults, CaseResult{JobID: accepted.JobID, RunID: accepted.RunID, CaseID: caseID, CaseNo: i + 1, Verdict: "accepted", Score: 100})
	}
	if err = service.ApplyResult(accepted); err != nil {
		t.Fatal(err)
	}
	if _, err = opened.DB.ExecContext(ctx, `INSERT INTO judge.contest_batches(id,contest_id,owner_id,created_at,status,total_solutions,total_contestants,total_problems,problem_labels) VALUES($1,$2,$3,now(),'running',2,1,2,'["A","B"]')`, batchID, contestID.String(), owner); err != nil {
		t.Fatal(err)
	}
	for i, item := range []struct {
		view   SubmissionView
		status string
	}{
		{finished, "done"}, {queued, "queued"},
	} {
		finishedAt := item.view.CurrentRevision.FinishedAt
		if item.status == "done" && finishedAt == nil {
			now := time.Now().UTC()
			finishedAt = &now
		}
		if _, err = opened.DB.ExecContext(ctx, `INSERT INTO judge.contest_batch_entries(id,batch_id,contestant,label,job_id,revision_id,testdata_revision_id,expected_case_ids,score_snapshot,status,verdict,score,max_score,submission_id,finished_at) VALUES($1,$2,'Alice',$3,$4,$5,$6,'[]','{}',$7,$8,$9,100,$10,$11)`, uuid.New(), batchID, []string{"A", "B"}[i], item.view.CurrentRevision.JobID, item.view.CurrentRevision.ProblemRevisionID, item.view.CurrentRevision.TestdataRevisionID, item.status, map[bool]string{true: "accepted", false: "queued"}[item.status == "done"], map[bool]float64{true: 100, false: 0}[item.status == "done"], item.view.ID, finishedAt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = service.TerminateContestBatch(ctx, outsider, contestID, batchID, false, "unauthorized"); !errors.Is(err, ErrSubmissionNotFound) {
		t.Fatalf("unauthorized termination error=%v", err)
	}
	if _, err = service.TerminateContestBatch(ctx, owner, uuid.New(), batchID, true, "wrong contest"); !errors.Is(err, ErrSubmissionNotFound) {
		t.Fatalf("wrong contest error=%v", err)
	}
	view, err := service.TerminateContestBatch(ctx, owner, contestID, batchID, false, " operator requested stop ")
	if err != nil {
		t.Fatal(err)
	}
	if view.Status != "terminated" || view.TerminatedAt == nil || view.CanTerminate || view.RemainingSolutions != 0 || len(view.Entries) != 0 {
		t.Fatalf("unexpected terminated view: %+v", view)
	}
	board, err := service.ContestBatch(ctx, owner, contestID, batchID, 0, false, BatchReadOptions{View: "standings"})
	if err != nil || len(board.Entries) != 2 {
		t.Fatalf("terminated standings: %+v, %v", board, err)
	}
	var finishedRaw, queuedRaw []byte
	if err = opened.DB.QueryRowContext(ctx, `SELECT data->'revision' FROM judge.revisions WHERE id=$1`, finished.CurrentRevision.ID.String()).Scan(&finishedRaw); err != nil {
		t.Fatal(err)
	}
	if err = opened.DB.QueryRowContext(ctx, `SELECT data->'revision' FROM judge.revisions WHERE id=$1`, queued.CurrentRevision.ID.String()).Scan(&queuedRaw); err != nil {
		t.Fatal(err)
	}
	var finishedRevision, queuedRevision SubmissionRevision
	if err = json.Unmarshal(finishedRaw, &finishedRevision); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(queuedRaw, &queuedRevision); err != nil {
		t.Fatal(err)
	}
	if finishedRevision.Status != SubmissionStatusDone || finishedRevision.Score != 100 || queuedRevision.Status != SubmissionStatusFailed || queuedRevision.VerdictCode != "system_error" || queuedRevision.Message != AdminTerminationMessage || queuedRevision.FinishedAt == nil {
		t.Fatalf("finished/unfinished revisions were not preserved/finalized: finished=%+v pending=%+v", finishedRevision, queuedRevision)
	}
	var finishedTerminated, queuedTerminated sql.NullString
	if err = opened.DB.QueryRowContext(ctx, `SELECT data->>'terminatedAt' FROM judge.outbox WHERE id=$1`, finished.CurrentRevision.JobID.String()).Scan(&finishedTerminated); err != nil {
		t.Fatal(err)
	}
	if err = opened.DB.QueryRowContext(ctx, `SELECT data->>'terminatedAt' FROM judge.outbox WHERE id=$1`, queued.CurrentRevision.JobID.String()).Scan(&queuedTerminated); err != nil {
		t.Fatal(err)
	}
	if finishedTerminated.Valid || !queuedTerminated.Valid {
		t.Fatalf("finished outbox terminated=%v pending outbox terminated=%v", finishedTerminated, queuedTerminated)
	}
	if _, err = service.TerminateContestBatch(ctx, owner, contestID, batchID, false, "repeat"); err != nil {
		t.Fatalf("idempotent termination: %v", err)
	}
	if err = service.DispatchContestBatchTerminations(ctx, func(context.Context, []uuid.UUID) error { return errors.New("redis unavailable") }); err == nil {
		t.Fatal("expected callback failure")
	}
	var signaled sql.NullTime
	if err = opened.DB.QueryRowContext(ctx, `SELECT termination_signaled_at FROM judge.contest_batches WHERE id=$1`, batchID).Scan(&signaled); err != nil || signaled.Valid {
		t.Fatalf("failed signal stamped batch: signaled=%v err=%v", signaled, err)
	}
	var calls int
	if err = service.DispatchContestBatchTerminations(ctx, func(_ context.Context, ids []uuid.UUID) error {
		calls++
		if len(ids) != 1 || ids[0] != queued.CurrentRevision.JobID {
			t.Fatalf("signal ids=%v, want only unfinished job %s", ids, queued.CurrentRevision.JobID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("signal callbacks=%d, want 1", calls)
	}
	if err = opened.DB.QueryRowContext(ctx, `SELECT termination_signaled_at FROM judge.contest_batches WHERE id=$1`, batchID).Scan(&signaled); err != nil || !signaled.Valid {
		t.Fatalf("successful signal not stamped: signaled=%v err=%v", signaled, err)
	}
	preparingID := uuid.New()
	if _, err = opened.DB.ExecContext(ctx, `INSERT INTO judge.contest_batches(id,contest_id,owner_id,created_at,status,total_solutions,total_contestants,total_problems,problem_labels) VALUES($1,$2,$3,now(),'preparing',0,0,0,'[]')`, preparingID, contestID.String(), owner); err != nil {
		t.Fatal(err)
	}
	preparing, err := service.TerminateContestBatch(ctx, owner, contestID, preparingID, false, "abort preparation")
	if err != nil || preparing.Status != "terminated" || preparing.TerminatedAt == nil {
		t.Fatalf("preparation abort view=%+v err=%v", preparing, err)
	}
	completedID := uuid.New()
	if _, err = opened.DB.ExecContext(ctx, `INSERT INTO judge.contest_batches(id,contest_id,owner_id,created_at,status,total_solutions,total_contestants,total_problems,problem_labels) VALUES($1,$2,$3,now(),'done',1,1,1,'[]')`, completedID, contestID.String(), owner); err != nil {
		t.Fatal(err)
	}
	if _, err = service.TerminateContestBatch(ctx, owner, contestID, completedID, false, "cannot stop completed batch"); !errors.Is(err, ErrContestBatchNotActive) {
		t.Fatalf("completed batch termination error=%v", err)
	}
}
