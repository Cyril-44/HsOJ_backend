package judge

import (
	"context"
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

func TestSQLAdminQueueTerminationAndReplay(t *testing.T) {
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
	if _, err = opened.DB.ExecContext(ctx, `INSERT INTO auth.users(id,email,password_hash,display_name) VALUES($1,$2,'fixture','Admin queue') ON CONFLICT(id) DO NOTHING`, owner, "admin-queue-"+uuid.NewString()+"@example.test"); err != nil {
		t.Fatal(err)
	}
	if err = service.UseDatabase(opened.DB); err != nil {
		t.Fatal(err)
	}
	created, err := service.Create(ctx, SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.AdminJudgeQueue(ctx, 1, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, item := range page.Items {
		if item.JobID == created.CurrentRevision.JobID {
			found = true
			if item.Status != "queued" || item.RevisionID != created.CurrentRevision.ID {
				t.Fatalf("unexpected queue item: %+v", item)
			}
		}
	}
	if !found {
		t.Fatal("persisted queued revision missing from admin queue")
	}
	if _, err = service.TerminateJudgeJob(ctx, owner, created.CurrentRevision.JobID, "retry me", func(context.Context, uuid.UUID) error { return errors.New("redis unavailable") }); !errors.Is(err, ErrJudgeUnavailable) {
		t.Fatalf("failed signal error=%v", err)
	}
	page, err = service.AdminJudgeQueue(ctx, 1, 100, "queued")
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, item := range page.Items {
		if item.JobID == created.CurrentRevision.JobID {
			found = true
		}
	}
	if !found {
		t.Fatal("failed signal changed the active queue")
	}
	signals := 0
	termination, err := service.TerminateJudgeJob(ctx, owner, created.CurrentRevision.JobID, "operator requested stop", func(_ context.Context, id uuid.UUID) error {
		signals++
		if id != created.CurrentRevision.JobID {
			t.Fatal("wrong signal id")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if termination.VerdictCode != "system_error" || termination.Message != "terminated by admin" || termination.Status != "failed" {
		t.Fatalf("unexpected terminal response: %+v", termination)
	}
	if _, err = service.TerminateJudgeJob(ctx, owner, created.CurrentRevision.JobID, "repeat", func(context.Context, uuid.UUID) error { signals++; return nil }); err != nil {
		t.Fatalf("repeat termination: %v", err)
	}
	if signals != 1 {
		t.Fatalf("termination signal count=%d", signals)
	}
	var dispatchable int
	if err = opened.DB.QueryRowContext(ctx, `SELECT count(*) FROM judge.outbox WHERE id=$1 AND deleted_at IS NULL AND data->>'publishedAt' IS NULL AND data->>'terminatedAt' IS NULL`, created.CurrentRevision.JobID.String()).Scan(&dispatchable); err != nil || dispatchable != 0 {
		t.Fatalf("terminated outbox dispatchable=%d err=%v", dispatchable, err)
	}
	if err = service.ApplyProgress("100-1", JobProgress{JobID: created.CurrentRevision.JobID.String(), RunID: created.CurrentRevision.RunID, Attempt: created.CurrentRevision.RevisionNo, Phase: ProgressCompiling}); err != nil {
		t.Fatal(err)
	}
	// A worker result published after receiving the signal is a safe replay.
	started, finished := time.Now(), time.Now()
	if err = service.ApplyResult(JobResult{JobID: created.CurrentRevision.JobID.String(), RunID: created.CurrentRevision.RunID, Attempt: created.CurrentRevision.RevisionNo, Verdict: "system_error", Message: AdminTerminationMessage, StartedAt: &started, FinishedAt: &finished, CaseResults: []CaseResult{}}); err != nil {
		t.Fatal(err)
	}
	accepted := JobResult{JobID: created.CurrentRevision.JobID.String(), RunID: created.CurrentRevision.RunID, Attempt: created.CurrentRevision.RevisionNo, Verdict: "accepted", Score: 100, CaseCount: len(created.CurrentRevision.ExpectedCaseIDs)}
	for i, id := range created.CurrentRevision.ExpectedCaseIDs {
		accepted.CaseResults = append(accepted.CaseResults, CaseResult{JobID: accepted.JobID, RunID: accepted.RunID, CaseID: id, CaseNo: i + 1, Verdict: "accepted", Score: 100})
	}
	if err = service.ApplyResult(accepted); err != nil {
		t.Fatal(err)
	}
	var revisionRaw []byte
	if err = opened.DB.QueryRowContext(ctx, `SELECT data->'revision' FROM judge.revisions WHERE id=$1`, created.CurrentRevision.ID.String()).Scan(&revisionRaw); err != nil {
		t.Fatal(err)
	}
	var revision SubmissionRevision
	if err = json.Unmarshal(revisionRaw, &revision); err != nil {
		t.Fatal(err)
	}
	if revision.Status != SubmissionStatusFailed || revision.VerdictCode != "system_error" || revision.Message != AdminTerminationMessage || revision.Score != 0 || revision.CompilationStatus != "failed" || revision.Progress != nil {
		t.Fatalf("late result changed terminal revision: %+v", revision)
	}
	if _, err = service.TerminateJudgeJob(ctx, owner, uuid.New(), "missing", func(context.Context, uuid.UUID) error { return nil }); !errors.Is(err, ErrSubmissionNotFound) {
		t.Fatalf("unknown job error=%v", err)
	}
}
