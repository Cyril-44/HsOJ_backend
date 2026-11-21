package integration

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

type temporaryObjects map[string]struct {
	record  judge.StoredObject
	content string
}

func (o temporaryObjects) Put(ctx context.Context, owner uuid.UUID, slug, content, mime string) (judge.StoredObject, error) {
	record, err := (testObjects{}).Put(ctx, owner, slug, content, mime)
	record.OwnerID = owner
	o[record.ID] = struct {
		record  judge.StoredObject
		content string
	}{record, content}
	return record, err
}
func (o temporaryObjects) Record(id string) (judge.StoredObject, bool) {
	r, ok := o[id]
	return r.record, ok
}
func (o temporaryObjects) PinnedRecord(id string) (judge.StoredObject, bool) { return o.Record(id) }
func (o temporaryObjects) Get(_ context.Context, id string) (string, error) {
	return o[id].content, nil
}

func TestSQLTemporarySubmissionRetainsDataAndRejudgeHistory(t *testing.T) {
	for _, inline := range []bool{false, true} {
		t.Run(map[bool]string{false: "source file", true: "editor source"}[inline], func(t *testing.T) { testSQLTemporarySubmission(t, inline) })
	}
}

func testSQLTemporarySubmission(t *testing.T, inline bool) {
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
	owner, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "temporary owner")
	if err != nil {
		t.Fatal(err)
	}
	outsider, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "other")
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
	objects := temporaryObjects{}
	input, _ := objects.Put(context.Background(), owner.ID, "", "1\n", "")
	answer, _ := objects.Put(context.Background(), owner.ID, "", "2\n", "")
	open := func() *judge.Service {
		service := judge.NewService(problems, sqlJudgeIdentities{accounts, domains})
		service.SetObjectStore(objects)
		service.SetStorageInfo("127.0.0.1:9000", "fixture", false)
		if err := service.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return service
	}
	var before, after int
	if err := db.DB.QueryRow(`SELECT count(*) FROM problem.problems`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	source, err := objects.Put(context.Background(), owner.ID, "", "int main(){}", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	request := judge.SubmissionInput{Actor: owner.ID, Language: "cpp/17", IdempotencyKey: uuid.NewString(), Temporary: &judge.TemporaryInput{TypeCode: "traditional", SourceFileID: uuid.MustParse(source.ID), Files: []judge.TemporaryFile{{Name: "main.cpp", FileID: uuid.MustParse(source.ID)}, {Name: "one.in", FileID: uuid.MustParse(input.ID)}, {Name: "one.out", FileID: uuid.MustParse(answer.ID)}}}}
	if inline {
		request.Temporary.SourceFileID = uuid.Nil
		request.Temporary.Source = "int main(){}"
		request.Temporary.Files = request.Temporary.Files[1:]
	}
	first, err := open().Create(context.Background(), request, func(context.Context, judge.Job) error { t.Fatal("published before commit"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	replay, err := open().Create(context.Background(), request, nil)
	if err != nil || replay.ID != first.ID {
		t.Fatal("persistent idempotency", err)
	}
	if err := db.DB.QueryRow(`SELECT count(*) FROM problem.problems`).Scan(&after); err != nil || after != before || !first.Temporary || first.ProblemID != uuid.Nil {
		t.Fatal("temporary run created a problem", err)
	}
	var sent judge.Job
	dispatch := func() {
		t.Helper()
		if err := open().DispatchJobs(context.Background(), func(_ context.Context, jobs []judge.Job) error {
			for _, job := range jobs {
				if job.SubmissionID == first.ID.String() {
					sent = job
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	dispatch()
	if sent.JobID == "" || sent.ProblemID != first.ID.String() || len(sent.Tests) != 1 || sent.Tests[0].Input != input.ID {
		t.Fatalf("pinned files lost: %+v", sent)
	}
	result := judge.JobResult{JobID: sent.JobID, RunID: sent.RunID, Attempt: 1, CaseCount: 1, Verdict: "accepted", Score: 100, CaseResults: []judge.CaseResult{{JobID: sent.JobID, RunID: sent.RunID, CaseID: sent.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: 17, PeakMemoryKB: 2048}}}
	if err := open().ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	files, err := open().CaseFileContext(context.Background(), owner.ID, first.ID, first.CurrentRevision.ID, sent.Tests[0].CaseID)
	if err != nil || len(files.Files) < 2 || files.UserID != owner.ID {
		t.Fatalf("targeted SQL case previews lost pinned files: %+v %v", files, err)
	}
	if _, err := open().CaseFiles(outsider.ID, first.ID, first.CurrentRevision.ID, sent.Tests[0].CaseID); !errors.Is(err, judge.ErrSubmissionForbidden) {
		t.Fatal("SQL case preview exposed private data", err)
	}
	view, err := open().View(owner.ID, first.ID)
	if err != nil || view.CurrentRevision.MaxTimeMS != 17 {
		t.Fatal("SQL result lost", err)
	}
	// Lightweight list projection must preserve SQL-derived metrics without source/cases/history.
	listed, total, err := open().ListPaged(owner.ID, judge.SubmissionQuery{UserIDs: []uuid.UUID{owner.ID}, Page: 1, PageSize: 20})
	if err != nil || total != 1 || len(listed) != 1 || listed[0].CurrentRevision.MaxTimeMS != 17 || len(listed[0].CurrentRevision.CaseResults) != 0 || listed[0].Source != nil {
		t.Fatalf("SQL list projection: %+v total=%d err=%v", listed, total, err)
	}
	if _, err := open().View(outsider.ID, first.ID); !errors.Is(err, judge.ErrSubmissionForbidden) {
		t.Fatal("private run exposed", err)
	}
	_, total, err = open().ListPaged(owner.ID, judge.SubmissionQuery{Scope: "public", UserIDs: []uuid.UUID{owner.ID}, Page: 1, PageSize: 20})
	if err != nil || total != 0 {
		t.Fatal("temporary run entered plaza", err)
	}
	if _, err := open().Rejudge(context.Background(), owner.ID, first.ID, "rerun pinned data", nil); err != nil {
		t.Fatal(err)
	}
	dispatch()
	code, err := objects.Get(context.Background(), sent.Sources[0].FileID)
	if err != nil || code != "int main(){}" {
		t.Fatal("SQL rejudge changed source", err)
	}
	if sent.Attempt != 2 || sent.Tests[0].Input != input.ID || sent.Tests[0].Answer != answer.ID {
		t.Fatal("rejudge lost immutable files")
	}
	reloaded, err := open().View(owner.ID, first.ID)
	if err != nil || len(reloaded.Revisions) != 2 || reloaded.Revisions[0].MaxTimeMS != 17 {
		t.Fatal("rejudge overwrote history", err)
	}
	var history int
	if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name='judge.submissions' AND entity_id=$1`, first.ID.String()).Scan(&history); err != nil || history < 2 {
		t.Fatal("missing immutable history", err)
	}
}

func TestSQLProblemSubmissionMetricPagesUseCurrentRevision(t *testing.T) {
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
	owner, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "metric owner")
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
	slug := "metric-" + uuid.NewString()
	detail, err := problems.CreateProblem(owner.ID, problem.ProblemInput{Slug: slug, TypeCode: "traditional", Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Metric pages"}}, Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(problems, owner.ID, slug, detail.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	if _, err := publishDataset(problems, owner.ID, slug, datasetInput{TypeCode: "traditional", Reason: "data", Groups: []problem.DraftGroup{{Name: "all", Score: 100, ScoringType: "sum", Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}}}}}); err != nil {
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
	ids := []uuid.UUID{}
	metrics := [][2]int64{{10, 100}, {4, 400}, {4, 200}, {0, 0}}
	for range metrics {
		v, err := open().Create(context.Background(), judge.SubmissionInput{Actor: owner.ID, ProblemSlug: slug, Language: "cpp/17", SourceText: "int main(){}", IdempotencyKey: uuid.NewString()}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	jobs := map[string]judge.Job{}
	if err := open().DispatchJobs(context.Background(), func(_ context.Context, items []judge.Job) error {
		for _, job := range items {
			jobs[job.SubmissionID] = job
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		job := jobs[ids[i].String()]
		if err := open().ApplyResult(judge.JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: 1, CaseCount: 1, Verdict: "accepted", Score: 100, CaseResults: []judge.CaseResult{{JobID: job.JobID, RunID: job.RunID, CaseID: job.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: metrics[i][0], PeakMemoryKB: metrics[i][1]}}}); err != nil {
			t.Fatal(err)
		}
	}
	order, _ := judge.ParseSubmissionSort("maxTimeMs:asc,peakMemoryKb:asc")
	query := judge.SubmissionQuery{ProblemSlug: slug, Sort: order, Page: 1, PageSize: 2}
	first, total, err := open().ListPaged(owner.ID, query)
	if err != nil || total != 4 || len(first) != 2 || first[0].ID != ids[2] || first[1].ID != ids[1] {
		t.Fatalf("SQL first metric page: %+v %d %v", first, total, err)
	}
	query.Page = 2
	second, total, err := open().ListPaged(owner.ID, query)
	if err != nil || total != 4 || len(second) != 2 || second[0].ID != ids[0] || second[1].ID != ids[3] {
		t.Fatal("SQL next metric page", total, err)
	}
	if _, err := open().Rejudge(context.Background(), owner.ID, ids[2], "use new metrics", nil); err != nil {
		t.Fatal(err)
	}
	query.Page = 1
	current, total, err := open().ListPaged(owner.ID, query)
	if err != nil || total != 4 || current[0].ID != ids[1] || current[1].ID != ids[0] {
		t.Fatal("rejudge sorted by obsolete revision", total, err)
	}
}
