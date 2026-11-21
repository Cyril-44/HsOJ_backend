package integration

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"

	contract "hsoj/api"
	"hsoj/internal/recaptcha"
	"hsoj/internal/store"
)

func TestSQLRecaptchaCurrentCAS(t *testing.T) {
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
}
