package integration

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/audit"
	"hsoj/internal/store"
)

func TestAuditIsSharedCompleteAndImmutable(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	first := audit.NewWithDB(db.DB)
	second := audit.NewWithDB(db.DB)
	actor := uuid.New()
	baseline := map[string]int{}
	for _, source := range []string{audit.SourceProblem, audit.SourcePermissions, audit.SourceTeam, audit.SourceBlog, audit.SourceContest} {
		_, baseline[source] = second.Query([]string{source}, 1, 20)
	}
	for _, source := range []string{audit.SourcePermissions, audit.SourceProblem, audit.SourceTeam, audit.SourceBlog, audit.SourceContest} {
		first.Record(source, "update", actor, "test", actor.String(), "integration update", "verify history", map[string]any{"before": 1, "after": 2})
	}
	// Write beyond the former 20,000 cap in SQL to exercise the real table,
	// indexes and query path without 20,001 network round trips.
	_, err = db.DB.Exec(`INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) SELECT gen_random_uuid(),'problem','edit',$1,'test',$2,'history','test','{}'::jsonb FROM generate_series(1,20001)`, actor, actor.String())
	if err != nil {
		t.Fatal(err)
	}
	items, total := second.Query([]string{"problem"}, 1, 20)
	if total != baseline[audit.SourceProblem]+20002 || len(items) != 20 {
		t.Fatalf("history truncated: total=%d page=%d", total, len(items))
	}
	for _, source := range []string{audit.SourcePermissions, audit.SourceTeam, audit.SourceBlog, audit.SourceContest} {
		items, total := second.Query([]string{source}, 1, 20)
		if total != baseline[source]+1 || len(items) < 1 || items[0].ActorID != actor || items[0].Detail["before"] != float64(1) {
			t.Fatalf("%s log lost: %+v total=%d", source, items, total)
		}
	}
	if _, err := db.DB.Exec(`UPDATE audit.events SET summary='rewrite' WHERE id=$1`, items[0].ID); err == nil {
		t.Fatal("database allowed audit rewrite")
	}
	if _, err := db.DB.Exec(`DELETE FROM audit.events WHERE id=$1`, items[0].ID); err == nil {
		t.Fatal("database allowed audit deletion")
	}
}
