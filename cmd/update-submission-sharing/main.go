// One-time conversion of the former source-based visibility policy. Runtime
// authorization uses only submission.sharing, never the old revision field.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/store"
)

func main() {
	apply := flag.Bool("apply", false, "initialize independent visibility settings; default only counts affected records")
	flag.Parse()
	if err := run(context.Background(), *apply); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, apply bool) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("database unavailable")
	}
	defer db.DB.Close()
	u, err := store.BeginUnit(db.DB, ctx, apply, uuid.Nil, "submission.sharing.initialize", "initialize independent submission visibility")
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	rows, err := u.Load("judge.submissions", "")
	if err != nil {
		return err
	}
	count := 0
	for i := range rows {
		var row map[string]json.RawMessage
		if err := json.Unmarshal(rows[i].Raw, &row); err != nil {
			return err
		}
		var header map[string]json.RawMessage
		if err := json.Unmarshal(row["submission"], &header); err != nil {
			return err
		}
		if _, exists := header["sharing"]; exists {
			continue
		}
		count++
		if !apply {
			continue
		}
		var submission judge.Submission
		if err := json.Unmarshal(row["submission"], &submission); err != nil {
			return err
		}
		var open bool
		if err := u.Tx.QueryRowContext(ctx, `SELECT COALESCE((data->'revision'->>'isOpenSource')::boolean,false) FROM judge.revisions WHERE parent_id=$1 AND id=$2 AND deleted_at IS NULL`, submission.ID.String(), submission.CurrentRevisionID.String()).Scan(&open); err != nil {
			return err
		}
		open = open && !submission.Temporary && submission.ContestID == uuid.Nil
		sharing := judge.SubmissionSharing{ID: uuid.New(), Version: 1, IsPublic: open, IsOpenSource: open, ChangedBy: submission.UserID, CreatedAt: time.Now().UTC(), Reason: "initialize independent submission visibility"}
		header["sharing"], _ = json.Marshal(sharing)
		row["submission"], _ = json.Marshal(header)
		row["sharingHistory"], _ = json.Marshal([]judge.SubmissionSharing{sharing})
		rows[i].Raw, err = json.Marshal(row)
		if err != nil {
			return err
		}
	}
	if apply {
		if err := u.Save(rows); err != nil {
			return err
		}
	}
	fmt.Printf("Affected submissions: %d; applied: %t\n", count, apply)
	return nil
}
