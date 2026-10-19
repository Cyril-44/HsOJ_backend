package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/domain"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
	"hsoj/internal/store"
)

type sqlJudgeIdentities struct {
	accounts *auth.Service
	domains  *domain.Service
}

func (i sqlJudgeIdentities) IsAdmin(id uuid.UUID) bool { return i.accounts.IsAdmin(id) }
func (i sqlJudgeIdentities) IsTeamMember(team, id uuid.UUID) bool {
	return i.domains.IsMember(team, id)
}

type testObjects struct{}

func (testObjects) Put(_ context.Context, _ uuid.UUID, slug, content, _ string) (judge.StoredObject, error) {
	id := uuid.NewString()
	hash := sha256.Sum256([]byte(content))
	return judge.StoredObject{ID: id, ObjectKey: id, Category: "userdata", ProblemSlug: slug, SHA256: hex.EncodeToString(hash[:]), Bytes: int64(len(content))}, nil
}
func (testObjects) Record(string) (judge.StoredObject, bool)    { return judge.StoredObject{}, false }
func (testObjects) Get(context.Context, string) (string, error) { return "", storage.ErrNotFound }

func TestSQLJudgeOutboxAndScoringSurviveRestart(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("a", "r", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	owner, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "judge owner")
	if err != nil {
		t.Fatal(err)
	}
	domains := domain.NewService(accounts)
	if err := domains.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	problems := problem.NewService(sqlProblemIdentities{accounts, domains})
	problems.SetDomainPermissions(domains)
	if err := problems.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	slug := "judge-" + uuid.NewString()
	detail, err := problems.CreateProblem(owner.ID, problem.ProblemInput{Slug: slug, TypeCode: "traditional", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "SQL scoring"}}, Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := problems.PublishRevision(owner.ID, slug, detail.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	if _, err := problems.PublishTestdataDraft(owner.ID, slug, problem.DraftInput{TypeCode: "traditional", Groups: []problem.DraftGroup{{Name: "full", ScoringType: "sum", Score: 200, Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}}}}, Reason: "publish data"}); err != nil {
		t.Fatal(err)
	}
	open := func() *judge.Service {
		s := judge.NewService(problems, sqlJudgeIdentities{accounts, domains})
		s.SetObjectStore(testObjects{})
		s.SetStorageInfo("127.0.0.1:9000", "fixture", false)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	first, second := open(), open()
	ctx := context.Background()
	request := judge.SubmissionInput{Actor: owner.ID, ProblemSlug: slug, Language: "python/3", SourceText: "print(2)", IdempotencyKey: uuid.NewString()}
	view, err := first.Create(ctx, request, func(context.Context, judge.Job) error { t.Fatal("publish before database commit"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	replay, err := second.Create(ctx, request, nil)
	if err != nil || replay.ID != view.ID {
		t.Fatalf("persistent idempotency failed: %v", err)
	}
	unavailable := errors.New("queue unavailable")
	if err := second.DispatchJobs(ctx, func(context.Context, judge.Job) error { return unavailable }); !errors.Is(err, unavailable) {
		t.Fatal("failed publish disappeared")
	}
	var sent judge.Job
	count := 0
	if err := open().DispatchJobs(ctx, func(_ context.Context, job judge.Job) error {
		count++
		sent = job
		var exists bool
		if err := db.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM judge.submissions WHERE id=$1)`, view.ID.String()).Scan(&exists); err != nil || !exists {
			t.Fatal("queue saw an uncommitted submission")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count != 1 || sent.JobID != view.CurrentRevision.JobID.String() {
		t.Fatalf("outbox count=%d", count)
	}
	results := judge.JobResult{JobID: sent.JobID, RunID: sent.RunID, Attempt: 1, CaseCount: 1, Verdict: "accepted", Score: 100, CaseResults: []judge.CaseResult{{JobID: sent.JobID, RunID: sent.RunID, CaseID: sent.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Score: 100}}}
	bad := results
	bad.RunID = "wrong-run"
	if err := open().ApplyResult(bad); !errors.Is(err, judge.ErrInvalidSubmission) {
		t.Fatal("mismatched run accepted")
	}
	if err := open().ApplyResult(results); err != nil {
		t.Fatal(err)
	}
	current, err := second.View(owner.ID, view.ID)
	if err != nil || current.CurrentRevision.Score != 200 || current.CurrentRevision.MaxScore == nil || *current.CurrentRevision.MaxScore != 200 {
		t.Fatalf("scoring snapshot lost across restart: %+v %v", current.CurrentRevision, err)
	}
	finished := *current.CurrentRevision.FinishedAt
	if err := first.ApplyResult(results); err != nil {
		t.Fatal(err)
	}
	current, err = second.View(owner.ID, view.ID)
	if err != nil || !current.CurrentRevision.FinishedAt.Equal(finished) {
		t.Fatal("replayed result rewrote history")
	}
	if _, err := second.Rejudge(ctx, owner.ID, view.ID, "rejudge", nil); err != nil {
		t.Fatal(err)
	}
	current, err = open().View(owner.ID, view.ID)
	if err != nil || len(current.Revisions) != 2 || current.CurrentRevision.RevisionNo != 2 {
		t.Fatal("rejudge history lost")
	}
}
