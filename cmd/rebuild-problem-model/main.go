// A one-time offline conversion. Legacy structures are confined to this command.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

type report struct {
	Bank            string            `json:"bank,omitempty"`
	SkippedProblems int               `json:"skippedProblems,omitempty"`
	MissingObjects  []missingObject   `json:"missingObjects,omitempty"`
	IdentityAliases map[string]string `json:"identityAliases,omitempty"`
	Blockers        []string          `json:"blockers,omitempty"`
	SourceTables    map[string]int64  `json:"sourceTables"`
	Problems        int               `json:"problems"`
	Revisions       int               `json:"revisions"`
	ACLs            int               `json:"aclRevisions"`
	Components      int               `json:"testdataComponents"`
	Applied         bool              `json:"applied"`
	StartedAt       time.Time         `json:"startedAt"`
	FinishedAt      time.Time         `json:"finishedAt"`
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "model rebuild failed:", err)
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("rebuild-problem-model", flag.ContinueOnError)
	apply := flags.Bool("apply", false, "write an empty destination; default only validates")
	schema := flags.String("schema", "db/schema.sql", "fresh current schema")
	identityArchive := flags.String("identity-archive", "", "checksum-verified historical user archive for unique-email identity mapping")
	bank := flags.String("bank", "", "convert only this bank slug; other problems remain in the unchanged source")
	output := flags.String("report", "", "private JSON report path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *output == "" {
		return errors.New("--report is required")
	}
	sourceURL, targetURL := os.Getenv("SOURCE_DATABASE_URL"), os.Getenv("TARGET_DATABASE_URL")
	if sourceURL == "" || targetURL == "" {
		return errors.New("SOURCE_DATABASE_URL and TARGET_DATABASE_URL are required")
	}
	if sourceURL == targetURL {
		return errors.New("source and destination must differ")
	}
	file, err := os.OpenFile(*output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("report path must be writable and new")
	}
	defer file.Close()
	result := &report{SourceTables: map[string]int64{}, StartedAt: time.Now().UTC()}
	defer func() { result.FinishedAt = time.Now().UTC(); _ = json.NewEncoder(file).Encode(result) }()
	source, err := pgx.Connect(ctx, sourceURL)
	if err != nil {
		return errors.New("source PostgreSQL unavailable")
	}
	defer source.Close(ctx)
	target, err := pgx.Connect(ctx, targetURL)
	if err != nil {
		return errors.New("destination PostgreSQL unavailable")
	}
	defer target.Close(ctx)
	var sourceID, targetID string
	if err := source.QueryRow(ctx, `SELECT current_database()||':'||(SELECT oid::text FROM pg_database WHERE datname=current_database())||':'||COALESCE(inet_server_addr()::text,'local')||':'||current_setting('port')`).Scan(&sourceID); err != nil {
		return err
	}
	if err := target.QueryRow(ctx, `SELECT current_database()||':'||(SELECT oid::text FROM pg_database WHERE datname=current_database())||':'||COALESCE(inet_server_addr()::text,'local')||':'||current_setting('port')`).Scan(&targetID); err != nil {
		return err
	}
	if sourceID == targetID {
		return errors.New("source and destination resolve to the same database")
	}
	var count int
	if err := target.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog','information_schema') AND table_type='BASE TABLE'`).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return errors.New("destination must be empty; repeated conversion is refused")
	}
	src, err := source.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer src.Rollback(ctx)
	if err := rejectLegacyDriveData(ctx, src); err != nil {
		result.Blockers = append(result.Blockers, err.Error())
		return err
	}
	model, err := readLegacy(ctx, src, result, *identityArchive, *bank)
	if err != nil {
		result.Blockers = append(result.Blockers, err.Error())
		return err
	}
	if !*apply {
		fmt.Printf("Validated %d problems; no database writes.\n", result.Problems)
		return nil
	}
	ddl, err := os.ReadFile(*schema)
	if err != nil {
		return errors.New("cannot read current schema")
	}
	dst, err := target.Begin(ctx)
	if err != nil {
		return err
	}
	defer dst.Rollback(ctx)
	if _, err := dst.Exec(ctx, string(ddl)); err != nil {
		return fmt.Errorf("fresh schema: %w", err)
	}
	if err := copyCommonTables(ctx, src, dst, model, result); err != nil {
		return err
	}
	if err := convertProblems(ctx, src, dst, model, result); err != nil {
		return err
	}
	if err := validateDestination(ctx, dst, model, result); err != nil {
		return err
	}
	if _, err := dst.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return fmt.Errorf("destination references: %w", err)
	}
	if err := dst.Commit(ctx); err != nil {
		return err
	}
	result.Applied = true
	fmt.Printf("Converted %d problems, %d revisions; original database unchanged.\n", result.Problems, result.Revisions)
	return nil
}

func qualified(name string) pgx.Identifier { return pgx.Identifier(strings.Split(name, ".")) }

func rejectLegacyDriveData(ctx context.Context, source pgx.Tx) error {
	for _, table := range []string{"storage.drive_nodes", "storage.file_versions", "storage.node_history"} {
		var exists bool
		if err := source.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
			return fmt.Errorf("inspect legacy personal drive table %s: %w", table, err)
		}
		if !exists {
			continue
		}
		var count int64
		if err := source.QueryRow(ctx, `SELECT count(*) FROM `+qualified(table).Sanitize()).Scan(&count); err != nil {
			return fmt.Errorf("inspect legacy personal drive table %s: %w", table, err)
		}
		if count > 0 {
			return fmt.Errorf("source contains %d rows in %s; this model-rebuild release cannot copy legacy personal-drive history. Use the matching prior model-rebuild release to prepare the database, then run cmd/migrate-drive-tree after applying db/migrations/file-manager.sql", count, table)
		}
	}
	return nil
}
