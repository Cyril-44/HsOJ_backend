package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/store"
)

// Only run against the explicitly named, disposable maintenance-test database.
func TestSQLRestorePreservesCurrentRowsAndCanBeReversed(t *testing.T) {
	url := os.Getenv("RESTORE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires an isolated restore test database")
	}
	db, e := store.Open(url)
	if e != nil {
		t.Fatal("isolated test database unavailable")
	}
	defer db.DB.Close()
	var name string
	if e = db.DB.QueryRow(`SELECT current_database()`).Scan(&name); e != nil || !strings.HasPrefix(name, "hsoj_restore_test_") {
		t.Fatal("refusing to use a non-test database")
	}
	ctx := context.Background()
	actor := uuid.New()
	if _, e = db.DB.Exec(`INSERT INTO auth.users(id,email,password_hash,role) VALUES($1,$2,'test-only','admin')`, actor, actor.String()+"@test.invalid"); e != nil {
		t.Fatal(e)
	}
	service := problem.NewService(nil)
	if e = service.UseDatabase(db.DB); e != nil {
		t.Fatal(e)
	}
	existing, e := service.CreateProblem(actor, problem.ProblemInput{Slug: "keep-current", TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144, Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Keep"}}})
	if e != nil {
		t.Fatal(e)
	}
	var before string
	if e = db.DB.QueryRow(`SELECT data::text FROM problem.problems WHERE id=$1`, existing.ID.String()).Scan(&before); e != nil {
		t.Fatal(e)
	}
	p, td := fixture()
	a := &archive{Problems: map[uuid.UUID]*legacyProblem{p.Problem.ID: p}, Testdata: map[uuid.UUID][]problem.TestDataRevision{p.Problem.ID: {td}}, Banks: map[uuid.UUID]problem.Bank{}, Tags: map[string]problem.Tag{}}
	count := func() int {
		var n int
		if e := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history`).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	originalCount := count()
	preview, e := restore(ctx, db.DB, a, actor, map[uuid.UUID]bool{}, false)
	if e != nil {
		t.Fatal(e)
	}
	if preview.Applied || len(preview.Problems) != 1 || count() != originalCount {
		t.Fatal("preview wrote data")
	}
	if p.Problem.OwnerID == actor || len(p.Revisions[0].Branches) != 0 {
		t.Fatal("preview mutated the source archive")
	}
	imported, e := restore(ctx, db.DB, a, actor, map[uuid.UUID]bool{}, true)
	if e != nil {
		t.Fatal(e)
	}
	if !imported.Applied || imported.ChangeID == "" {
		t.Fatal("missing import operation")
	}
	got, e := service.Problem(actor, p.Problem.Slug)
	if e != nil {
		t.Fatal(e)
	}
	if got.CurrentRevision.State != problem.StateDraft || got.CurrentRevision.Branches[0].Language != "en-US" || len(got.Revisions) != 2 {
		t.Fatal("current service cannot read restored history")
	}
	draft, e := service.TestdataDraft(actor, p.Problem.Slug)
	if e != nil || draft.Groups[0].Score != 100 {
		t.Fatalf("draft unreadable: %v", e)
	}
	var after string
	db.DB.QueryRow(`SELECT data::text FROM problem.problems WHERE id=$1`, existing.ID.String()).Scan(&after)
	if after != before {
		t.Fatal("existing problem changed")
	}
	afterCount := count()
	second, e := restore(ctx, db.DB, a, actor, map[uuid.UUID]bool{}, true)
	if e != nil || len(second.Problems) != 0 || len(second.Skipped) != 1 || count() != afterCount {
		t.Fatalf("repeat was not idempotent: %v", e)
	}
	// A later invalid problem must reject the entire plan before any insert.
	valid, _ := fixture()
	valid.Problem.Slug = "aaa-valid"
	invalid, _ := fixture()
	invalid.Problem.Slug = "zzz-invalid"
	invalid.Revisions[0].Locales[0].Title = " "
	bad := &archive{Problems: map[uuid.UUID]*legacyProblem{valid.Problem.ID: valid, invalid.Problem.ID: invalid}}
	if _, e = restore(ctx, db.DB, bad, actor, nil, true); e == nil || count() != afterCount {
		t.Fatal("failed validation partially imported data")
	}
	id, e := uuid.Parse(imported.ChangeID)
	if e != nil {
		t.Fatal(e)
	}
	if e = db.RollbackChange(ctx, id, actor, "test rollback"); e != nil {
		t.Fatal(e)
	}
	if _, e = service.Problem(actor, p.Problem.Slug); e != problem.ErrNotFound {
		t.Fatalf("rollback did not hide imported problem: %v", e)
	}
	if count() <= afterCount {
		t.Fatal("rollback erased history")
	}
	if _, e = service.Problem(actor, existing.Slug); e != nil {
		t.Fatal("rollback affected existing problem")
	}
	var raw json.RawMessage
	if e = db.DB.QueryRow(`SELECT data FROM problem.revisions WHERE id=$1 AND deleted_at IS NOT NULL`, imported.Problems[0].CurrentRevision.String()).Scan(&raw); e != nil {
		t.Fatal("revision was physically removed")
	}
}
