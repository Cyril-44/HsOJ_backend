package judge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/platform/config"
	"hsoj/internal/store"
)

func batchFixtureDB(t *testing.T) *store.Store {
	t.Helper()
	dsn := os.Getenv("LIVE_DATABASE_URL")
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || !strings.HasPrefix(u.Path, "/hsoj_ci_") {
		t.Skip("isolated PostgreSQL fixture required")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DB.Close() })
	return db
}

func TestSQLContestBatchChecksConfiguredLimitsBeforePreparingJobs(t *testing.T) {
	db := batchFixtureDB(t)
	s, problems, _, owner, _, _, _ := newJudgeFixture(t)
	detail, data, err := problems.SystemPublishedInputs("judge-task")
	if err != nil || countCases(data) == 0 {
		t.Fatalf("missing fixture: %v", err)
	}
	if err := s.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	sources := []ContestBatchSource{
		{Contestant: "Alice", Label: "A", Code: "abc", Problem: detail, Testdata: data},
		{Contestant: "Bob", Label: "A", Code: "def", Problem: detail, Testdata: data},
	}
	check := func(limits config.ContestBatchConfig, want error) {
		t.Helper()
		s.SetContestBatchLimits(limits)
		_, err := s.CreateContestBatch(context.Background(), owner, uuid.New(), sources, nil, []string{"A"}, func() error {
			t.Fatal("oversized batch reached commit")
			return nil
		})
		if err != want {
			t.Fatalf("unexpected batch limit error: got %v, want %v", err, want)
		}
	}
	limits := config.DefaultContestBatchConfig()
	limits.MaxSources = 1
	check(limits, ErrContestBatchSourceLimit)
	limits.MaxSources = 2
	limits.MaxSingleSourceBytes = 2
	check(limits, ErrContestBatchSourceLimit)
	limits.MaxSingleSourceBytes = 3
	limits.MaxSourceBytes = 5
	check(limits, ErrContestBatchSourceLimit)
	limits.MaxSourceBytes = 6
	limits.MaxCases = int64(countCases(data))*2 - 1
	check(limits, ErrContestBatchCaseLimit)
}

func TestSQLContestBatchScaleAndStandings(t *testing.T) {
	db := batchFixtureDB(t)
	s, problems, _, owner, _, _, objects := newJudgeFixture(t)
	detail, data, err := problems.SystemPublishedInputs("judge-task")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	count := 53
	if os.Getenv("HSOJ_BATCH_SCALE_TEST") == "1" {
		count = 7500
	}
	labels := []string{"a", "B", "c", "D"}
	now := time.Now()
	batch, contest := uuid.New(), uuid.New()
	sources := make([]ContestBatchSource, 0, count*len(labels))
	for _, label := range labels {
		for i := 1; i <= count; i++ {
			code := fmt.Sprintf("// %s %d", label, i)
			if i == 1 {
				code = ""
			}
			sources = append(sources, ContestBatchSource{Contestant: fmt.Sprintf("C%d", i), Label: label, Code: code, Problem: detail, Testdata: data})
		}
	}
	start := time.Now()
	prepared, entries, err := s.prepareBatchSolutions(ctx, owner, batch, nil, sources, now)
	if err != nil {
		t.Fatal(err)
	}
	seenSource, seenRun := map[string]bool{}, map[string]bool{}
	for i, sol := range prepared {
		job := sol.job()
		if err := job.Validate(); err != nil {
			t.Fatal(err)
		}
		if sol.template != prepared[i/count*count].template || seenSource[sol.main.ID] || seenRun[job.RunID] || job.Sources[0].FileID != sol.main.ID || objects.contents[sol.main.ID] != sources[i].Code || job.JobID != entries[i].JobID.String() {
			t.Fatalf("incorrect shared inputs or solution identity at %d", i)
		}
		seenSource[sol.main.ID], seenRun[job.RunID] = true, true
	}
	t.Logf("prepared and verified %d submissions, %d tests each, in %v (in-memory object store)", len(entries), len(prepared[0].job().Tests), time.Since(start))
	tx, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO auth.users(id,email,password_hash,display_name) VALUES($1,$2,'fixture','scale test')`, owner, owner.String()+"@example.test"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO contest.contests(parent_id,id,data) VALUES('',$1,'{"name":"scale test"}')`, contest.String()); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO judge.contest_batches(id,contest_id,owner_id,created_at,status,total_solutions,total_contestants,total_problems,problem_labels) VALUES($1,$2,$3,now(),'queued',$4,$5,4,'["a","B","c","D"]')`, batch, contest.String(), owner, len(entries), count); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if err = insertBatchSolutions(ctx, tx, batch, prepared, entries); err != nil {
		t.Fatal(err)
	}
	t.Logf("inserted %d canonical submissions and jobs in %v (isolated PostgreSQL transaction)", len(entries), time.Since(start))
	if _, err = tx.ExecContext(ctx, `UPDATE judge.contest_batch_entries SET score=CASE WHEN contestant='C3' THEN 99 ELSE 100 END WHERE batch_id=$1 AND label='a' AND contestant IN ('C1','C2','C3')`, batch); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	last, err := batchStandings(ctx, tx, batch, false, BatchReadOptions{Page: (count-1)/ContestBatchPageSize + 1, Sort: "contestant"}, count)
	if err != nil || len(last) != ((count-1)%ContestBatchPageSize+1)*len(labels) || last[len(last)-1].Contestant != fmt.Sprintf("C%d", count) || last[len(last)-1].Rank != 4 || last[0].SubmissionID != nil {
		t.Fatalf("last page: rows=%d err=%v", len(last), err)
	}
	first, err := batchStandings(ctx, tx, batch, true, BatchReadOptions{Sort: "problem:a", Desc: true}, count)
	if err != nil || len(first) != ContestBatchPageSize*len(labels) || first[0].Rank != 1 || first[4].Rank != 1 || first[8].Rank != 3 || first[8].Contestant != "C3" || first[0].SubmissionID == nil {
		t.Fatalf("first page: rows=%d err=%v", len(first), err)
	}
	t.Logf("read first and last standings pages in %v", time.Since(start))
}

func TestSQLContestBatchBackpressure(t *testing.T) {
	db := batchFixtureDB(t)
	ctx := context.Background()
	s := NewService(nil, nil)
	if err := s.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	client := isolatedRedis(t)
	stream := "scale-" + uuid.NewString()
	tickets := make([]redis.Z, 256)
	for i := range tickets {
		tickets[i] = redis.Z{Score: float64(i), Member: fmt.Sprint(i)}
	}
	if err := client.ZAdd(ctx, stream+":ready", tickets...).Err(); err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, isBatch := range []bool{true, false} {
		j := baseJob()
		j.JobID = uuid.NewString()
		entry := queuedJob{Job: j}
		if isBatch {
			entry.BatchID = uuid.NewString()
		}
		raw, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.DB.ExecContext(ctx, `INSERT INTO judge.outbox(parent_id,id,data) VALUES('',$1,$2)`, j.JobID, raw); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.JobID)
	}
	t.Cleanup(func() { _, _ = db.DB.Exec(`DELETE FROM judge.outbox WHERE parent_id='' AND id=ANY($1::text[])`, ids) })
	if err := s.DispatchReadyJobs(ctx, client, stream); err != nil {
		t.Fatal(err)
	}
	seen := func(id string) bool {
		_, err := client.ZScore(ctx, stream+":ready", id).Result()
		if err != nil && err != redis.Nil {
			t.Fatal(err)
		}
		return err == nil
	}
	if seen(ids[0]) || !seen(ids[1]) {
		t.Fatal("interactive work must pass the bulk watermark")
	}
	if err := client.Del(ctx, stream+":ready").Err(); err != nil {
		t.Fatal(err)
	}
	if err := s.DispatchReadyJobs(ctx, client, stream); err != nil {
		t.Fatal(err)
	}
	if !seen(ids[0]) || seen(ids[1]) {
		t.Fatal("deferred job was lost or published job was duplicated")
	}
}
