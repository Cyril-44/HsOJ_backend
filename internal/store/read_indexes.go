package store

import (
	"context"
	"database/sql"
	_ "embed"
	"strings"
)

//go:embed read_indexes.sql
var readIndexes string

// ApplyReadIndexes adds read indexes without rebuilding tables or rewriting history.
// Concurrent index builds must execute outside business transactions.
func ApplyReadIndexes(ctx context.Context, db *sql.DB) error {
	for _, statement := range strings.Split(readIndexes, ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}
