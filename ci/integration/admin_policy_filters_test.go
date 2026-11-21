package integration

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	contract "hsoj/api"
	"hsoj/internal/audit"
	"hsoj/internal/recaptcha"
	"hsoj/internal/store"
)

func TestSQLRecaptchaCurrentCASAndHistoryFilters(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.py isolated LIVE_DATABASE_URL")
	}
	db, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	ctx := context.Background()
	first, second := recaptcha.New(db.DB), recaptcha.New(db.DB)
	actor := uuid.New()
	before, err := first.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	flags := recaptcha.Defaults()
	login, ok := contract.Match("POST", "/auth/login")
	if !ok {
		t.Fatal("login missing from catalog")
	}
	flags[login.OperationID] = false
	saved, err := first.Update(ctx, actor, flags, before.RevisionNo, "SQL configurable operations")
	if err != nil {
		t.Fatal(err)
	}
	read, err := second.Current(ctx)
	if err != nil || read.ID != saved.ID || read.Enabled[login.OperationID] {
		t.Fatalf("cross-instance policy: %+v %v", read, err)
	}
	if _, err = second.Update(ctx, actor, flags, before.RevisionNo, "stale overwrite"); !errors.Is(err, recaptcha.ErrConflict) {
		t.Fatalf("concurrency: %v", err)
	}
	var rows int
	if err = db.DB.QueryRow(`SELECT count(*) FROM auth.recaptcha_settings`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("settings rows=%d err=%v", rows, err)
	}
	at := time.Date(2026, 2, 3, 12, 0, 0, 0, time.UTC)
	end := at.Add(time.Second)
	logs := audit.NewWithDB(db.DB)
	for _, row := range []struct {
		source, code string
		who          uuid.UUID
		when         time.Time
	}{
		{"problem", "SharedCode", actor, at}, {"team", "SharedCode", actor, at}, {"problem", "OtherCode", actor, at}, {"problem", "SharedCode", uuid.New(), at}, {"problem", "SharedCode", actor, end},
	} {
		_, err = db.DB.Exec(`INSERT INTO audit.events(id,source,action,actor_id,summary,occurred_at) VALUES($1,$2,$3,$4,'filter test',$5)`, uuid.New(), row.source, row.code, row.who, row.when)
		if err != nil {
			t.Fatal(err)
		}
	}
	filter := audit.Filter{Actions: []string{"problem:SharedCode"}, ActorIDs: []string{actor.String()}, From: &at, To: &end}
	items, total := logs.QueryFiltered(filter, 1, 1)
	if total != 1 || len(items) != 1 || items[0].Source != "problem" {
		t.Fatalf("SQL log filters: %+v %d", items, total)
	}
	id := uuid.New()
	for _, table := range []string{"problem.tags", "team.user_overrides", "translate.config"} {
		_, err = db.DB.Exec(`INSERT INTO audit.row_history(change_id,table_name,parent_id,entity_id,after_data,actor_id,action,reason,occurred_at) VALUES($1,$2,'',$3,'{}',$4,'SharedCode','whole operation',$5)`, id, table, uuid.NewString(), actor, at)
		if err != nil {
			t.Fatal(err)
		}
	}
	operations, total, err := db.FilteredChanges(ctx, filter, 1, 1)
	if err != nil || total != 1 || len(operations) != 1 || operations[0].ID != id || operations[0].Rows != 3 || len(operations[0].Sources) != 3 {
		t.Fatalf("filter split operation: %+v total=%d err=%v", operations, total, err)
	}
	options, err := db.ChangeActionOptions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, option := range options {
		if option.Source == "permissions" && option.Action == "SharedCode" {
			found = true
		}
	}
	if !found {
		t.Fatal("catalog omitted a different category of the same transaction")
	}
}
