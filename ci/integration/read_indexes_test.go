package integration

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

func TestReadIndexesInstallWithOwnerAndCheckWithoutDDL(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var historyBefore int
	if err := db.DB.QueryRowContext(ctx, `SELECT count(*) FROM audit.row_history`).Scan(&historyBefore); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckReadIndexes(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	// Only the isolated CI database is modified; the missing index is rebuilt below.
	if _, err := db.DB.ExecContext(ctx, `DROP INDEX judge.judge_submission_contest`); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckReadIndexes(ctx, db.DB); err == nil || !strings.Contains(err.Error(), "judge.judge_submission_contest") {
		t.Fatal("missing contest index was not identified", err)
	}
	var exists bool
	if err := db.DB.QueryRowContext(ctx, `SELECT to_regclass('judge.judge_submission_contest') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatal("readiness check unexpectedly created an index", err)
	}
	for range 2 {
		if err := store.ApplyReadIndexes(ctx, db.DB); err != nil {
			t.Fatal("owner installation must be repeatable", err)
		}
	}
	t.Run("restricted API role", func(t *testing.T) {
		var superuser bool
		if err := db.DB.QueryRowContext(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname=current_user`).Scan(&superuser); err != nil {
			t.Fatal(err)
		}
		if !superuser {
			t.Skip("this optional role-boundary fixture needs role-management privileges")
		}
		role := "hsoj_index_reader_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := db.DB.ExecContext(ctx, `CREATE ROLE `+role+` NOLOGIN NOINHERIT`); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := db.DB.Exec(`REVOKE USAGE ON SCHEMA problem,domain,judge,content FROM ` + role); err != nil {
				t.Error(err)
			}
			if _, err := db.DB.Exec(`DROP ROLE ` + role); err != nil {
				t.Error(err)
			}
		}()
		if _, err := db.DB.ExecContext(ctx, `GRANT USAGE ON SCHEMA problem,domain,judge,content TO `+role); err != nil {
			t.Fatal(err)
		}
		limited, err := store.Open(dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer limited.DB.Close()
		limited.DB.SetMaxOpenConns(1)
		limited.DB.SetMaxIdleConns(1)
		if _, err := limited.DB.ExecContext(ctx, `SET ROLE `+role); err != nil {
			t.Fatal(err)
		}
		if err := store.ApplyReadIndexes(ctx, limited.DB); err == nil {
			t.Fatal("restricted role unexpectedly received index-creation privileges")
		}
		if err := store.CheckReadIndexes(ctx, limited.DB); err != nil {
			t.Fatal("installer readiness check must work without table ownership", err)
		}
	})
	var historyAfter int
	if err := db.DB.QueryRowContext(ctx, `SELECT count(*) FROM audit.row_history`).Scan(&historyAfter); err != nil || historyAfter != historyBefore {
		t.Fatal("read-index maintenance changed business history", err)
	}
}
