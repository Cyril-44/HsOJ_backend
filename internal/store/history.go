package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

var ErrHistoryConflict = errors.New("the affected rows changed after this operation")
var ErrChangeNotFound = errors.New("operation not found")

type Change struct {
	ID         uuid.UUID `json:"id"`
	Actor      uuid.UUID `json:"actorId"`
	Action     string    `json:"action"`
	Reason     string    `json:"reason"`
	OccurredAt time.Time `json:"occurredAt"`
	Rows       int       `json:"rows"`
}

func (s *Store) Changes(ctx context.Context, page, size int) ([]Change, int, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 100 {
		size = 20
	}
	var count int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(DISTINCT change_id) FROM audit.row_history WHERE table_name LIKE 'domain.%' OR table_name LIKE 'problem.%' OR table_name LIKE 'content.%'`).Scan(&count); err != nil {
		return nil, 0, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT change_id,actor_id,action,reason,min(occurred_at),count(*) FROM audit.row_history WHERE table_name LIKE 'domain.%' OR table_name LIKE 'problem.%' OR table_name LIKE 'content.%' GROUP BY change_id,actor_id,action,reason ORDER BY min(occurred_at) DESC LIMIT $1 OFFSET $2`, size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.ID, &c.Actor, &c.Action, &c.Reason, &c.OccurredAt, &c.Rows); err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, count, rows.Err()
}

// Rollback changes rows only if they still match the original operation's
// result. It creates a new operation and preserves all previous history.
func (s *Store) RollbackChange(ctx context.Context, id, actor uuid.UUID, reason string) error {
	u, err := BeginUnit(s.DB, ctx, true, actor, "rollback", reason)
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	rows, err := u.Tx.QueryContext(ctx, `SELECT table_name,parent_id,entity_id,before_data,after_data FROM audit.row_history WHERE change_id=$1 ORDER BY id`, id)
	if err != nil {
		return err
	}
	type reversal struct {
		row           Row
		before, after []byte
	}
	changes := []reversal{}
	for rows.Next() {
		var c reversal
		if err := rows.Scan(&c.row.Table, &c.row.Parent, &c.row.ID, &c.before, &c.after); err != nil {
			rows.Close()
			return err
		}
		if source := businessTables[c.row.Table]; source != "team" && source != "permissions" && source != "problem" && source != "blog" && source != "contest" {
			rows.Close()
			return ErrHistoryConflict
		}
		changes = append(changes, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(changes) == 0 {
		return ErrChangeNotFound
	}
	restored := []Row{}
	for _, c := range changes {
		var current []byte
		var hidden sql.NullTime
		err := u.Tx.QueryRowContext(ctx, `SELECT data,deleted_at FROM `+tableName(c.row.Table)+` WHERE parent_id=$1 AND id=$2 FOR UPDATE`, c.row.Parent, c.row.ID).Scan(&current, &hidden)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		live := err == nil && !hidden.Valid
		if (c.after == nil && live) || (c.after != nil && (!live || !equalJSON(current, c.after))) {
			return ErrHistoryConflict
		}
		if live {
			c.row.Raw = current
			u.before[rowKey(c.row)] = c.row
		}
		if c.before != nil {
			c.row.Raw = c.before
			restored = append(restored, c.row)
		}
	}
	return u.Save(restored)
}
