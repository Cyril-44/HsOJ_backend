// Package social stores Markdown documents, team admissions and direct messages
// in PostgreSQL. Redis carries notifications only, never message history.
package social

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

var (
	ErrInvalid   = errors.New("invalid social input")
	ErrNotFound  = errors.New("resource not found")
	ErrForbidden = errors.New("permission denied")
	ErrConflict  = errors.New("resource changed")
)

type Service struct {
	DB     *sql.DB
	Redis  *redis.Client
	Prefix string
}

func New(db *sql.DB, client *redis.Client) (*Service, error) {
	name := ""
	if db != nil {
		tables := []string{"content.pastes", "content.paste_revisions", "domain.team_invitations", "domain.team_invitation_revisions", "community.chat_conversations", "community.chat_messages", "community.chat_outbox", "community.favorites", "community.favorite_revisions"}
		var count int
		if err := db.QueryRow(`SELECT current_database(),(SELECT count(*) FROM unnest($1::text[]) AS t(name) WHERE to_regclass(t.name) IS NOT NULL)`, tables).Scan(&name, &count); err != nil {
			return nil, err
		}
		if count != len(tables) {
			return nil, fmt.Errorf("community schema is missing; apply the reviewed social DDL before starting API")
		}
		var deletedColumns int
		if err := db.QueryRow(`SELECT count(*) FROM information_schema.columns WHERE table_schema='content' AND table_name='pastes' AND column_name IN ('deleted_at','deleted_by')`).Scan(&deletedColumns); err != nil {
			return nil, err
		}
		if deletedColumns != 2 {
			return nil, fmt.Errorf("Pastebin recycle-bin schema is missing; apply db/migrations/paste-recycle-bin.sql as the database owner before starting API")
		}
	}
	return &Service{DB: db, Redis: client, Prefix: "hsoj:chat:" + name + ":"}, nil
}

type Page[T any] struct {
	Items    []T `json:"items"`
	Total    int `json:"total"`
	Page     int `json:"page"`
	PageSize int `json:"pageSize"`
}

func Bounds(page, size int) (int, int) {
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 30
	}
	if size > 100 {
		size = 100
	}
	if page > 1000000 {
		page = 1000000
	}
	return page, size
}
func validBody(body string, max int) bool {
	return strings.TrimSpace(body) != "" && validText(body, max)
}
func validText(value string, max int) bool {
	return len(value) <= max && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}
func missing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
func event(ctx context.Context, tx *sql.Tx, actor uuid.UUID, source, action, target string, detail any) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,detail) VALUES($1,$2,$3,$4,$2,$5,$3,$6)`, uuid.New(), source, action, actor, target, raw)
	return err
}
