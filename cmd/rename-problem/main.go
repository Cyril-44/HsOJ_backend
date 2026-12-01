// Rename a problem identity without rewriting immutable content/file/judge history.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	problemService "hsoj/internal/problem"
)

func rename(ctx context.Context, db *sql.DB, from, to string, apply bool) error {
	pattern := regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,127}$`)
	if !pattern.MatchString(from) || !pattern.MatchString(to) || from == to {
		return errors.New("provide distinct valid --from and --to identifiers")
	}
	var id, actor uuid.UUID
	if err := db.QueryRowContext(ctx, `SELECT id,owner_id FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL`, from).Scan(&id, &actor); err != nil {
		return err
	}
	if apply {
		service := problemService.NewService()
		if err := service.UseDatabase(db); err != nil {
			return err
		}
		_, err := service.RenameProblem(actor, from, problemService.RenameProblemInput{Slug: to, ExpectedProblemID: id, ConfirmLinkLoss: true, Reason: "rename problem " + from + " to " + to})
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM problem.problems WHERE slug=$1)`, to).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errors.New("target identifier already exists")
	}
	var linked bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM translate.tasks WHERE deleted_at IS NULL AND data->'task'->>'status' IN ('pending','running') AND (data->'task'->>'problemId'=$1 OR (data->'task'->>'problemId' IS NULL AND data->'task'->>'problemSlug'=$2)))`, id.String(), from).Scan(&linked); err != nil {
		return err
	}
	if linked {
		return errors.New("pending translations must finish before renaming")
	}
	var contestCount int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM contest.contests WHERE deleted_at IS NULL AND EXISTS(SELECT 1 FROM jsonb_array_elements(data->'problems') p WHERE p->>'problemSlug'=$1)`, from).Scan(&contestCount); err != nil {
		return err
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM storage.files WHERE problem_slug=$1`, from).Scan(&count); err != nil {
		return err
	}
	fmt.Printf("preflight %s -> %s; same problem UUID %s; %d file bindings; %d contest links; no active translations\n", from, to, id, count, contestCount)
	return nil
}

func main() {
	from := flag.String("from", "", "current identifier")
	to := flag.String("to", "", "new identifier")
	apply := flag.Bool("apply", false, "write the audited rename (default: preflight only)")
	confirmLinkLoss := flag.Bool("confirm-link-loss", false, "confirm old URLs may stop resolving")
	flag.Parse()
	dsn := os.Getenv("DATABASE_URL")
	if strings.TrimSpace(dsn) == "" {
		fmt.Fprintln(os.Stderr, "set DATABASE_URL; stop API writes before --apply")
		os.Exit(2)
	}
	if *apply && !*confirmLinkLoss {
		fmt.Fprintln(os.Stderr, "--apply requires --confirm-link-loss")
		os.Exit(2)
	}
	db, err := sql.Open("pgx", dsn)
	if err == nil {
		defer db.Close()
		err = rename(context.Background(), db, *from, *to, *apply)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rename stopped:", err)
		os.Exit(1)
	}
}
