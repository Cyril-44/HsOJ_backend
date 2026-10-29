package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"regexp"
	"strings"
)

//go:embed read_indexes.sql
var readIndexes string

var readIndexPattern = regexp.MustCompile(`^CREATE (?:UNIQUE )?INDEX CONCURRENTLY IF NOT EXISTS ([a-z_]+) ON ([a-z_]+)\.([a-z_]+)\(`)

// CheckReadIndexes inspects the catalog without requiring table ownership or DDL.
// Installers may run this check with the normal restricted API account.
func CheckReadIndexes(ctx context.Context, db *sql.DB) error {
	for _, statement := range strings.Split(readIndexes, ";") {
		statement = strings.TrimSpace(statement)
		if statement == "" {
			continue
		}
		match := readIndexPattern.FindStringSubmatch(statement)
		if match == nil {
			return fmt.Errorf("invalid embedded read-index definition")
		}
		index, table := match[2]+"."+match[1], match[2]+"."+match[3]
		var ready bool
		err := db.QueryRowContext(ctx, `SELECT COALESCE((
 SELECT indisvalid AND indisready FROM pg_catalog.pg_index
 WHERE indexrelid=to_regclass($1) AND indrelid=to_regclass($2)
),false)`, index, table).Scan(&ready)
		if err != nil {
			return fmt.Errorf("check read index %s: %w", index, err)
		}
		if !ready {
			return fmt.Errorf("read index %s is missing or not ready; install indexes with a table-owner maintenance account", index)
		}
	}
	return nil
}

// ApplyReadIndexes adds read indexes without rebuilding tables or rewriting history.
// Concurrent index builds must execute outside business transactions.
func ApplyReadIndexes(ctx context.Context, db *sql.DB) error {
	for _, statement := range strings.Split(readIndexes, ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("install read indexes with a table-owner maintenance account: %w", err)
		}
	}
	return CheckReadIndexes(ctx, db)
}
