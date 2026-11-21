package integration

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

// Only immutable objects use a fixture; business rows use the isolated DB.
type outputObjects struct {
	testObjects
	mu      sync.Mutex
	records map[string]judge.StoredObject
}

func (s *outputObjects) Put(ctx context.Context, owner uuid.UUID, slug, content, kind string) (judge.StoredObject, error) {
	record, err := s.testObjects.Put(ctx, owner, slug, content, kind)
	s.mu.Lock()
	s.records[record.ID] = record
	s.mu.Unlock()
	return record, err
}
func (s *outputObjects) Record(id string) (judge.StoredObject, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[id]
	return record, ok
}

func TestSQLOutputAnswersPersistAndRejudgeOriginalObjects(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("a", "r", time.Minute, time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	owner, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "Answer owner")
	if err != nil {
		t.Fatal(err)
	}
	domains := teamModel.NewService(accounts)
	if err := domains.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	problems := problem.NewService(sqlProblemIdentities{accounts, domains})
	if err := problems.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	slug := "answers-" + uuid.NewString()
	detail, err := problems.CreateProblem(owner.ID, problem.ProblemInput{Slug: slug, TypeCode: "output_only", Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, Branches: []problem.LocalizedContent{{Branch: "Default", Language: "en-US", Title: "Answers"}}, Languages: []problem.ProblemLanguage{}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(problems, owner.ID, slug, detail.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	if _, err := publishDataset(problems, owner.ID, slug, datasetInput{TypeCode: "output_only", Reason: "publish", Groups: []problem.DraftGroup{{Name: "answers", Score: 100, ScoringType: "sum", Cases: []problem.DraftCase{{Type: "output_only", ExpectedOutput: problem.Asset{Text: "42"}}, {Type: "output_only", ExpectedOutput: problem.Asset{Text: "84"}, Config: map[string]any{"submissionFile": "custom.out"}}}}}}); err != nil {
		t.Fatal(err)
	}
	objects := &outputObjects{records: map[string]judge.StoredObject{}}
	open := func() *judge.Service {
		s := judge.NewService(problems, sqlJudgeIdentities{accounts, domains})
		s.SetObjectStore(objects)
		s.SetStorageInfo("127.0.0.1:9000", "fixture", false)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	input := judge.SubmissionInput{Actor: owner.ID, ProblemSlug: slug, IdempotencyKey: uuid.NewString(), Answers: []judge.AnswerInput{{Name: "answer1.out", Data: []byte(strings.Repeat("X", 4096) + "FULL_CONTENT_END")}, {Name: "custom.out", Data: []byte("84")}}}
	created, err := open().Create(t.Context(), input, nil)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := open().View(owner.ID, created.ID)
	if err != nil || len(restored.Answers) != 2 || restored.Answers[0].FileID != created.Answers[0].FileID || !restored.Answers[0].Truncated || len(restored.Answers[0].Preview) != 1024 {
		t.Fatalf("lost submitted object metadata: %v", err)
	}
	var row string
	if err := db.DB.QueryRow(`SELECT data::text FROM judge.submissions WHERE id=$1`, created.ID).Scan(&row); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row, "FULL_CONTENT_END") {
		t.Fatal("full upload stored in business row")
	}
	replay, err := open().Create(t.Context(), input, nil)
	if err != nil || replay.ID != created.ID {
		t.Fatal("lost persistent idempotency")
	}
	var original judge.Job
	if err := open().DispatchJobs(t.Context(), func(_ context.Context, jobs []judge.Job) error {
		for _, job := range jobs {
			if job.SubmissionID == created.ID.String() {
				original = job
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rejudged, err := open().Rejudge(t.Context(), owner.ID, created.ID, "verify original files", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := open().DispatchJobs(t.Context(), func(_ context.Context, jobs []judge.Job) error {
		if jobs[0].JobID != rejudged.CurrentRevision.JobID.String() {
			t.Fatal("wrong rejudge job")
		}
		for i, test := range jobs[0].Tests {
			if test.Submission != original.Tests[i].Submission {
				t.Fatal("original file changed on restart")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	final, err := open().View(owner.ID, created.ID)
	if err != nil || len(final.Revisions) != 2 || final.CurrentRevision.SourceSHA256 != created.CurrentRevision.SourceSHA256 {
		t.Fatal("lost revision history")
	}
	serialized, _ := json.Marshal(final.Answers)
	if strings.Contains(string(serialized), "FULL_CONTENT_END") {
		t.Fatal("preview exposed full content")
	}
	// A later dataset can add answer names absent from every old upload.
	// Restarted services must still queue the whole batch and keep old files.
	if _, err := publishDataset(problems, owner.ID, slug, datasetInput{TypeCode: "output_only", Reason: "add required answer", Groups: []problem.DraftGroup{{Name: "expanded", Score: 100, ScoringType: "sum", Cases: []problem.DraftCase{
		{Type: "output_only", ExpectedOutput: problem.Asset{Text: "42"}},
		{Type: "output_only", ExpectedOutput: problem.Asset{Text: "84"}, Config: map[string]any{"submissionFile": "custom.out"}},
		{Type: "output_only", ExpectedOutput: problem.Asset{Text: "new answer"}, Config: map[string]any{"submissionFile": "new.out"}},
	}}}}); err != nil {
		t.Fatal(err)
	}
	if err := accounts.SetRole(owner.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if count, err := open().RejudgeProblem(t.Context(), owner.ID, slug, "rejudge expanded answer set"); err != nil || count != 1 {
		t.Fatalf("batch after dataset update: count=%d err=%v", count, err)
	}
	var batch judge.Job
	if err := open().DispatchJobs(t.Context(), func(_ context.Context, jobs []judge.Job) error {
		for _, job := range jobs {
			if job.SubmissionID == created.ID.String() {
				batch = job
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(batch.Tests) != 3 || batch.Tests[0].Submission != original.Tests[0].Submission || batch.Tests[1].Submission != original.Tests[1].Submission || batch.Tests[2].Submission != "" {
		t.Fatalf("expanded job changed original files or fabricated an answer: %+v", batch.Tests)
	}
	if err := batch.Validate(); err != nil {
		t.Fatal(err)
	}
	afterBatch, err := open().View(owner.ID, created.ID)
	if err != nil || len(afterBatch.Revisions) != 3 || len(afterBatch.Answers) != 2 || afterBatch.CurrentRevision.TestdataRevisionID == created.CurrentRevision.TestdataRevisionID {
		t.Fatalf("expanded rejudge did not retain files/history: %+v %v", afterBatch, err)
	}
}
