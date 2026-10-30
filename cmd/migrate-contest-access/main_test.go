package main

import (
	"context"
	"encoding/json"
	"flag"
	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/domain"
	"hsoj/internal/store"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLContestAccessConversionAndRollback(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("a", "r", time.Minute, time.Hour)
	if err = accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	owner, _, err := accounts.Register(uuid.NewString()+"@example.test", "password1234", "owner")
	if err != nil {
		t.Fatal(err)
	}
	reader, _, err := accounts.Register(uuid.NewString()+"@example.test", "password1234", "reader")
	if err != nil {
		t.Fatal(err)
	}
	manager, _, err := accounts.Register(uuid.NewString()+"@example.test", "password1234", "staff")
	if err != nil {
		t.Fatal(err)
	}
	domains := domain.NewService(accounts)
	if err = domains.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	team, err := domains.CreateTeam(owner.ID, domain.TeamInput{Name: "Legacy fixture", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	ids := []uuid.UUID{uuid.New(), uuid.New()}
	u, err := store.BeginUnit(db.DB, context.Background(), true, owner.ID, "legacy fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	defer u.Tx.Rollback()
	records := []store.Row{}
	for i, id := range ids {
		origin, visibility := domain.GlobalDomainID, "global"
		if i == 1 {
			origin = team.ID
			visibility = "domain"
		}
		records = append(records, store.NewRow("domain.contests", origin.String(), id.String(), map[string]any{"id": id, "domainId": origin, "name": "Legacy fixture", "createdBy": owner.ID, "createdAt": time.Now().UTC(), "startsAt": time.Now().Add(-time.Hour), "endsAt": time.Now().Add(time.Hour), "format": "fully_open", "visibility": visibility, "participation": "domain_members", "scoreBasis": "best", "scoreboardVisibility": "live", "ownScoreVisible": true, "problems": []domain.ContestProblem{{Label: "A", ProblemSlug: "fixture"}}}))
	}
	records = append(records, store.NewRow("domain.participants", ids[1].String(), manager.ID.String(), "manager"), store.NewRow("domain.participants", ids[1].String(), owner.ID.String(), "manager"), store.NewRow("domain.global_overrides", "", reader.ID.String(), domain.Override{Allow: (1 << 4) | (1 << 6) | (1 << 3)}))
	records = append(records, store.NewRow("domain.global_overrides", "", owner.ID.String(), domain.Override{Allow: 1 << 3}), store.NewRow("domain.domain_overrides", team.ID.String(), reader.ID.String(), domain.Override{Allow: 1 << 3}))
	if err = u.Save(records); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAINTENANCE_DATABASE_URL", dsn)
	oldArgs, oldFlags := os.Args, flag.CommandLine
	defer func() { os.Args = oldArgs; flag.CommandLine = oldFlags }()
	invoke := func(args ...string) {
		t.Helper()
		flag.CommandLine = flag.NewFlagSet("fixture", flag.ContinueOnError)
		os.Args = append([]string{"fixture"}, args...)
		if err := run(); err != nil {
			t.Fatal(err)
		}
	}
	before := 0
	if err = db.DB.QueryRow(`SELECT count(*) FROM domain.contest_acl_revisions`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	invoke()
	count := 0
	db.DB.QueryRow(`SELECT count(*) FROM domain.contest_acl_revisions`).Scan(&count)
	if count != before {
		t.Fatal("preflight wrote ACL rows")
	}
	backup := filepath.Join(t.TempDir(), "before.json")
	invoke("--apply", "--backup", backup, "--schema", "../../db/contest-acl.sql")
	fi, err := os.Stat(backup)
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Fatal("conversion evidence must be private")
	}
	public, ok := domains.Contest(ids[0])
	if !ok || !domains.CanViewContest(reader.ID, public) {
		t.Fatal("root public grant missing")
	}
	private, ok := domains.Contest(ids[1])
	if !ok || domains.CanViewContest(reader.ID, private) {
		t.Fatal("team contest became public")
	}
	access, err := domains.ContestAccess(manager.ID, ids[1], time.Now())
	if err != nil || !access.Manage || access.AssignPermissions {
		t.Fatalf("old staff conversion: %+v %v", access, err)
	}
	var evidence int
	if err = db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE action='MigrateContestACL' AND restorable`).Scan(&evidence); err != nil || evidence != 0 {
		t.Fatal("legacy conversion evidence cannot restore an obsolete runtime format")
	}
	for _, key := range []struct{ table, parent, id string }{{"domain.global_overrides", "", owner.ID.String()}, {"domain.domain_overrides", team.ID.String(), reader.ID.String()}} {
		var exists bool
		err = db.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+key.table+` WHERE parent_id=$1 AND id=$2 AND deleted_at IS NULL)`, key.parent, key.id).Scan(&exists)
		if err != nil || !exists {
			t.Fatal("conversion removed an unchanged override")
		}
	}
	var current []byte
	db.DB.QueryRow(`SELECT data FROM domain.contests WHERE id=$1`, ids[0].String()).Scan(&current)
	var data map[string]any
	json.Unmarshal(current, &data)
	if _, ok = data["visibility"]; ok {
		t.Fatal("legacy visibility retained")
	}
	if _, ok = data["participation"]; ok {
		t.Fatal("legacy mode retained")
	}
	var attendance bool
	if err = db.DB.QueryRow(`SELECT data FROM domain.participants WHERE parent_id=$1 AND id=$2`, ids[1].String(), manager.ID.String()).Scan(&attendance); err != nil || !attendance {
		t.Fatalf("legacy participant role retained: %v", err)
	}
	var override []byte
	db.DB.QueryRow(`SELECT data FROM domain.global_overrides WHERE id=$1`, reader.ID.String()).Scan(&override)
	var mask domain.Override
	json.Unmarshal(override, &mask)
	if mask.Allow != 1<<3 {
		t.Fatal("retired capabilities retained")
	}
	db.DB.QueryRow(`SELECT count(*) FROM domain.contest_acl_revisions`).Scan(&count)
	invoke("--rollback", backup)
	var afterRollback int
	db.DB.QueryRow(`SELECT count(*) FROM domain.contest_acl_revisions`).Scan(&afterRollback)
	if afterRollback != count {
		t.Fatal("rollback deleted history")
	}
	for _, old := range records {
		var raw []byte
		if err = db.DB.QueryRow(`SELECT data FROM `+old.Table+` WHERE parent_id=$1 AND id=$2`, old.Parent, old.ID).Scan(&raw); err != nil || digest(raw) != digest(old.Raw) {
			t.Fatalf("rollback mismatch: %s %v", old.Table, err)
		}
	}
	invoke("--apply", "--backup", filepath.Join(t.TempDir(), "retry.json"), "--schema", "../../db/contest-acl.sql")
	if actual, ok := domains.Contest(ids[0]); !ok || !domains.CanViewContest(reader.ID, actual) {
		t.Fatal("conversion could not be retried after rollback")
	}
}
