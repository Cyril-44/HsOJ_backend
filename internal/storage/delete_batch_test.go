package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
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
	workspace := wireProblemWorkspace(t, s, st.DB, owner, slug)
	ids := []string{}
	for i := 0; i < 60; i++ {
		f, err := s.PutNamed(ctx, ProblemFile, owner, slug, uuid.NewString()+".in", "immutable", "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, f.ID)
	}
	var baselineTestdataRevisions int
	if err := st.DB.QueryRow(`SELECT count(*) FROM problem.section_revisions sr JOIN problem.problems p ON p.id=sr.problem_id WHERE p.slug=$1 AND sr.section='testdata'`, slug).Scan(&baselineTestdataRevisions); err != nil {
		t.Fatal(err)
	}
	assertCounts := func(active, manifests, testdataRevisions, events int) {
		t.Helper()
		var a, h, revisions, e int
		err := st.DB.QueryRow(`SELECT
		 (SELECT f.file_count FROM problem.problems p JOIN problem.revisions r ON r.id=p.current_revision_id JOIN storage.problem_file_revisions f ON f.id=r.file_manifest_id WHERE p.slug=$1),
		 (SELECT count(*) FROM storage.problem_file_revisions WHERE problem_slug=$1),
		 (SELECT count(*) FROM problem.section_revisions sr JOIN problem.problems p ON p.id=sr.problem_id WHERE p.slug=$1 AND sr.section='testdata'),
		 (SELECT count(*) FROM audit.events WHERE target_id=$1 AND action='file_delete')`, slug).Scan(&a, &h, &revisions, &e)
		if err != nil || a != active || h != manifests || revisions != testdataRevisions || e != events {
			t.Fatalf("active/manifests/testdata-revisions/audit=%d/%d/%d/%d want %d/%d/%d/%d: %v", a, h, revisions, e, active, manifests, testdataRevisions, events, err)
		}
	}
	assertCounts(60, 60, baselineTestdataRevisions, 0)
	if err := s.DeleteProblemFiles(ctx, owner, slug, append(append([]string{}, ids...), uuid.NewString()), "missing", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ID: %v", err)
	}
	guardError := errors.New("reference fixture")
	if err := s.DeleteProblemFiles(ctx, owner, slug, ids, "guard", func(*sql.Tx) error { return guardError }); !errors.Is(err, guardError) {
		t.Fatal(err)
	}
	assertCounts(60, 60, baselineTestdataRevisions, 0)
	// Fail the required immutable manifest insert after the file rows have been
	// staged. The deletion and its problem testdata revision must roll back.
	_, err = st.DB.Exec(`CREATE FUNCTION storage.batch_delete_fixture_reject() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.action='delete' AND NEW.reason='fixture rollback' THEN RAISE EXCEPTION 'fixture rollback'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER batch_delete_fixture_reject BEFORE INSERT ON storage.problem_file_revisions FOR EACH ROW EXECUTE FUNCTION storage.batch_delete_fixture_reject()`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := st.DB.Exec(`DROP FUNCTION storage.batch_delete_fixture_reject() CASCADE`); err != nil {
			t.Error(err)
		}
	})
	if err := s.DeleteProblemFiles(ctx, owner, slug, ids, "fixture rollback", nil); err == nil {
		t.Fatal("manifest history failure reported success")
	}
	assertCounts(60, 60, baselineTestdataRevisions, 0)
	checks := 0
	guard := func(*sql.Tx) error {
		checks++
		tx, err := st.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var id string
		err = tx.QueryRow(`SELECT id FROM problem.problems WHERE slug=$1 FOR UPDATE NOWAIT`, slug).Scan(&id)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "55P03" {
			return errors.New("reference guard ran without the problem row lock")
		}

		return nil
	}
	if err := s.DeleteProblemFiles(ctx, owner, slug, ids, "selection", guard); err != nil || checks != 1 {
		t.Fatalf("delete/checks=%d: %v", checks, err)
	}
	assertCounts(0, 61, baselineTestdataRevisions+1, 0)
	// Guards reuse the write transaction, even when competing batches fill
	// the small connection pool.
	st.DB.SetMaxOpenConns(2)
	parallelCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	failures := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			failures <- s.DeleteProblemFiles(parallelCtx, owner, slug, append([]string{}, ids...), "concurrent retry", func(guardTx *sql.Tx) error {
				time.Sleep(10 * time.Millisecond)
				var value int
				return guardTx.QueryRowContext(parallelCtx, `SELECT 1`).Scan(&value)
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
	assertCounts(0, 61, baselineTestdataRevisions+1, 0)
	if err := s.DeleteProblemFiles(ctx, owner, slug, ids, "repeat", nil); err != nil {
		t.Fatal(err)
	}
	assertCounts(0, 61, baselineTestdataRevisions+1, 0)
	history, err := workspace.History(owner, slug, "files", 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := func() error {
		editor, err := workspace.Editor(owner, slug)
		if err != nil {
			return err
		}
		_, err = workspace.RestoreEditor(owner, slug, history.Items[1].ID, editor.Version, []string{"files"}, "restore selection")
		return err
	}(); err != nil {
		t.Fatal(err)
	}
	assertCounts(60, 61, baselineTestdataRevisions+2, 0)
	if raw, err := s.Get(ctx, ids[0]); err != nil || raw != "immutable" {
		t.Fatalf("restored bytes=%q: %v", raw, err)
	}
}
