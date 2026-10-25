package storage

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

// LIVE_DATABASE_URL is supplied only by the isolated PostgreSQL CI harness.
func TestLiveDeleteBatchAtomicHistory(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated LIVE_DATABASE_URL required")
	}
	st, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB.Close() })
	ctx := context.Background()
	owner := uuid.New()
	if _, err := st.DB.Exec(`INSERT INTO auth.users(id,email,password_hash) VALUES($1,$2,'fixture')`, owner, owner.String()+"@delete.local"); err != nil {
		t.Fatal(err)
	}
	s, err := New(s3Fixture(t), "fixture-access", "fixture-secret", "delete-fixture", false, st.DB)
	if err != nil {
		t.Fatal(err)
	}
	slug := "delete-" + uuid.NewString()
	ids := []string{}
	for i := 0; i < 60; i++ {
		f, err := s.PutNamed(ctx, ProblemFile, owner, slug, uuid.NewString()+".in", "immutable", "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, f.ID)
	}
	assertCounts := func(active, history, events int) {
		t.Helper()
		var a, h, e int
		err := st.DB.QueryRow(`SELECT
		 (SELECT file_count FROM storage.problem_file_revisions WHERE problem_slug=$1 ORDER BY revision_no DESC LIMIT 1),
		 (SELECT count(*) FROM storage.problem_file_revisions WHERE problem_slug=$1),
		 (SELECT count(*) FROM audit.events WHERE target_id=$1 AND action='file_delete')`, slug).Scan(&a, &h, &e)
		if err != nil || a != active || h != history || e != events {
			t.Fatalf("active/history/audit=%d/%d/%d want %d/%d/%d: %v", a, h, e, active, history, events, err)
		}
	}
	assertCounts(60, 60, 0)
	if err := s.DeleteProblemFiles(ctx, owner, slug, append(append([]string{}, ids...), uuid.NewString()), "missing", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ID: %v", err)
	}
	guardError := errors.New("reference fixture")
	if err := s.DeleteProblemFiles(ctx, owner, slug, ids, "guard", func() error { return guardError }); !errors.Is(err, guardError) {
		t.Fatal(err)
	}
	assertCounts(60, 60, 0)
	// Fail the audit insert after all file rows have been updated. Everything,
	// including the per-file history triggers, must roll back in the same unit.
	_, err = st.DB.Exec(`CREATE FUNCTION storage.batch_delete_fixture_reject() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN IF NEW.action='file_delete' AND NEW.reason='fixture rollback' THEN RAISE EXCEPTION 'fixture rollback'; END IF; RETURN NEW; END $$;
	CREATE TRIGGER batch_delete_fixture_reject BEFORE INSERT ON audit.events FOR EACH ROW EXECUTE FUNCTION storage.batch_delete_fixture_reject()`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := st.DB.Exec(`DROP FUNCTION storage.batch_delete_fixture_reject() CASCADE`); err != nil {
			t.Error(err)
		}
	})
	if err := s.DeleteProblemFiles(ctx, owner, slug, ids, "fixture rollback", nil); err == nil {
		t.Fatal("audit failure reported success")
	}
	assertCounts(60, 60, 0)
	checks := 0
	guard := func() error {
		checks++
		var held bool
		// A separate transaction must be unable to acquire the business lock.
		tx, err := st.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := tx.QueryRow(`SELECT pg_try_advisory_xact_lock(742103)`).Scan(&held); err != nil {
			return err
		}
		if held {
			return errors.New("reference guard ran without business lock")
		}
		return nil
	}
	if err := s.DeleteProblemFiles(ctx, owner, slug, ids, "selection", guard); err != nil || checks != 1 {
		t.Fatalf("delete/checks=%d: %v", checks, err)
	}
	assertCounts(0, 61, 1)
	// Even with two connections, concurrent batches must leave one available
	// for the reference guard, rather than all waiting while holding a connection.
	st.DB.SetMaxOpenConns(2)
	parallelCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	failures := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			failures <- s.DeleteProblemFiles(parallelCtx, owner, slug, append([]string{}, ids...), "concurrent retry", func() error {
				time.Sleep(10 * time.Millisecond)
				var value int
				return st.DB.QueryRowContext(parallelCtx, `SELECT 1`).Scan(&value)
			})
		}()
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatalf("concurrent deletion stalled: %v", err)
		}
	}
	assertCounts(0, 61, 1)
	if err := s.DeleteProblemFiles(ctx, owner, slug, ids, "repeat", nil); err != nil {
		t.Fatal(err)
	}
	assertCounts(0, 61, 1)
	history, err := s.ProblemFileHistory(ctx, slug, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RestoreProblemFiles(ctx, owner, slug, history.Items[1].ID, history.CurrentRevision, "restore selection", nil); err != nil {
		t.Fatal(err)
	}
	assertCounts(60, 62, 1)
	if raw, err := s.Get(ctx, ids[0]); err != nil || raw != "immutable" {
		t.Fatalf("restored bytes=%q: %v", raw, err)
	}
	var nodeIDs []string
	for i := 0; i < 2; i++ {
		n, err := s.Upload(ctx, owner, uuid.NewString()+".txt", "text/plain", "node history")
		if err != nil {
			t.Fatal(err)
		}
		nodeIDs = append(nodeIDs, n.ID)
	}
	if err := s.DeleteNodes(ctx, owner, nodeIDs, "drive selection"); err != nil {
		t.Fatal(err)
	}
	var nodeHistory, nodeAudit int
	if err := st.DB.QueryRow(`SELECT (SELECT count(*) FROM storage.node_history WHERE node_id=ANY($1::uuid[])), (SELECT count(*) FROM audit.events WHERE target_id=$2 AND action='file_delete_batch')`, nodeIDs, owner.String()).Scan(&nodeHistory, &nodeAudit); err != nil || nodeHistory != 4 || nodeAudit != 1 {
		t.Fatalf("drive history/audit=%d/%d: %v", nodeHistory, nodeAudit, err)
	}
	restored, err := s.RestoreVersion(ctx, owner, uuid.MustParse(nodeIDs[0]), 1)
	if err != nil || restored.Version != 2 {
		t.Fatalf("restore drive version: %+v %v", restored, err)
	}
}
