// Package store provides SQL transactions and immutable operation history.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

type Store struct {
	DB             *sql.DB
	RestoreContest func(context.Context, *sql.Tx, uuid.UUID, string, json.RawMessage, json.RawMessage, string) (json.RawMessage, json.RawMessage, error)
	RestoreProblem func(context.Context, *sql.Tx, uuid.UUID, string, json.RawMessage, json.RawMessage, string) error
}

// Open connects (pgx stdlib) and pings the database.
func Open(databaseURL string) (*Store, error) {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &Store{DB: db}, nil
}
