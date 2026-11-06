package audit

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
)

func TestSQLFilterGroupsAndRawSelectionUnion(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires LIVE_DATABASE_URL pointing to an isolated database loaded from db/schema.sql")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})

	actorA, actorB := uuid.New(), uuid.New()
	at := time.Date(2026, 2, 3, 12, 0, 0, 0, time.UTC)
	rows := []struct {
		source, action, summary string
		actor                   uuid.UUID
		offset                  time.Duration
	}{
		{SourceAuth, "login_success", "auth", actorA, 0},
		{SourceUser, "account_update", "account", actorA, time.Second},
		{SourceUser, "drive_upload", "upload", actorB, 2 * time.Second},
		{SourceUser, "drive_share", "share", actorB, 3 * time.Second},
		{SourceUser, "drivexfoo", "literal-prefix", actorA, 4 * time.Second},
		{SourceProblem, "file_upload", "problem-file", actorA, 5 * time.Second},
		{SourceAdmin, "role_change", "admin", actorA, 6 * time.Second},
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO audit.events(id,source,action,actor_id,summary,occurred_at)
			VALUES($1,$2,$3,$4,$5,$6)`, uuid.New(), row.source, row.action, row.actor, row.summary, at.Add(row.offset)); err != nil {
			t.Fatalf("insert %+v: %v", row, err)
		}
	}
	service := NewWithDB(db)
	summaries := func(filter Filter, page, size int) []string {
		items, total := service.QueryFiltered(filter, page, size)
		if total != len(items) && page == 1 && size >= total {
			t.Fatalf("filter %+v total=%d page=%d", filter, total, len(items))
		}
		out := make([]string, 0, len(items))
		for _, item := range items {
			out = append(out, item.Summary)
		}
		return out
	}
	assert := func(got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("summaries=%v want=%v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("summaries=%v want=%v", got, want)
			}
		}
	}
	allActors := []string{actorA.String(), actorB.String()}

	assert(summaries(Filter{Groups: []string{GroupAccountSecurity}, ActorIDs: allActors}, 1, 100),
		"literal-prefix", "account", "auth")
	assert(summaries(Filter{Groups: []string{GroupDriveOperations}, ActorIDs: allActors}, 1, 100),
		"share", "upload")
	assert(summaries(Filter{
		Sources: []string{SourceProblem}, Actions: []string{SourceAuth + ":login_success"},
		Groups: []string{GroupDriveOperations}, ActorIDs: allActors,
	}, 1, 100), "problem-file", "share", "upload", "auth")

	from, to := at.Add(2*time.Second), at.Add(4*time.Second)
	assert(summaries(Filter{
		Sources:  []string{SourceUser},
		ActorIDs: []string{actorB.String()},
		From:     &from,
		To:       &to,
	}, 1, 100), "share", "upload")

	from, to = at.Add(3*time.Second), at.Add(5*time.Second)
	assert(summaries(Filter{
		Groups: []string{GroupAccountSecurity, GroupDriveOperations}, ActorIDs: []string{actorB.String()},
		From: &from, To: &to,
	}, 1, 100), "share")

	items, total := service.QueryFiltered(Filter{Groups: []string{GroupAccountSecurity}, ActorIDs: allActors}, 2, 2)
	if total != 3 || len(items) != 1 {
		t.Fatalf("security page: total=%d items=%+v", total, items)
	}
	if items[0].Summary != "auth" {
		t.Fatalf("security page summary=%q", items[0].Summary)
	}
}
