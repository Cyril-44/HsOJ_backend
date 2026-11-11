package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"

	"hsoj/internal/audit"
)

var ErrHistoryConflict = errors.New("the affected rows changed after this operation")
var ErrEvidenceOnly = errors.New("imported audit evidence; restore through the converted resource history")
var ErrChangeNotFound = errors.New("operation not found")

type Change struct {
	ID         uuid.UUID `json:"id"`
	Actor      uuid.UUID `json:"actorId"`
	Action     string    `json:"action"`
	Reason     string    `json:"reason"`
	OccurredAt time.Time `json:"occurredAt"`
	Rows       int       `json:"rows"`
	Restorable bool      `json:"restorable"`
	Sources    []string  `json:"sources"`
}

// Group entire changes before filtering. Matching one category must never
// turn a multi-row transaction into a partial operation or a partial rollback.
func changesCTE() string {
	tables := make([]string, 0, len(businessTables))
	for table := range businessTables {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	source := "CASE table_name"
	for _, table := range tables {
		source += " WHEN '" + table + "' THEN '" + businessTables[table] + "'"
	}
	source += " ELSE 'admin' END"
	return `WITH relevant AS (SELECT DISTINCT change_id FROM audit.row_history WHERE table_name LIKE 'domain.%' OR table_name LIKE 'problem.%' OR table_name LIKE 'content.%'), changes AS (SELECT change_id,actor_id,action,reason,min(occurred_at) AS occurred_at,count(*) AS rows,bool_and(restorable) AS restorable,jsonb_agg(DISTINCT ` + source + `) AS sources FROM audit.row_history WHERE change_id IN (SELECT change_id FROM relevant) GROUP BY change_id,actor_id,action,reason) `
}
func (s *Store) Changes(ctx context.Context, page, size int) ([]Change, int, error) {
	return s.FilteredChanges(ctx, audit.Filter{}, page, size)
}
func (s *Store) FilteredChanges(ctx context.Context, filter audit.Filter, page, size int) ([]Change, int, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 100 {
		size = 20
	}
	// Date/actor apply to the grouped operation. Category/action selection is
	// evaluated against each source touched by that operation.
	predicate := filter.SQLPredicate("source")
	where := ` WHERE EXISTS (SELECT 1 FROM jsonb_array_elements_text(sources) AS selected(source) WHERE ` + predicate + `)`
	args := filter.Args()
	var total int
	if err := s.DB.QueryRowContext(ctx, changesCTE()+`SELECT count(*) FROM changes`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.DB.QueryContext(ctx, changesCTE()+`SELECT change_id,actor_id,action,reason,occurred_at,rows,restorable,sources FROM changes`+where+` ORDER BY occurred_at DESC,change_id DESC LIMIT $7 OFFSET $8`, append(args, size, (page-1)*size)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		var c Change
		var raw []byte
		if err := rows.Scan(&c.ID, &c.Actor, &c.Action, &c.Reason, &c.OccurredAt, &c.Rows, &c.Restorable, &raw); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal(raw, &c.Sources); err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}
func (s *Store) ChangeActionOptions(ctx context.Context) ([]audit.ActionOption, error) {
	rows, err := s.DB.QueryContext(ctx, changesCTE()+`SELECT DISTINCT source,action FROM changes CROSS JOIN LATERAL jsonb_array_elements_text(sources) AS selected(source) ORDER BY source,action`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []audit.ActionOption{}
	for rows.Next() {
		var o audit.ActionOption
		if err := rows.Scan(&o.Source, &o.Action); err != nil {
			return nil, err
		}
		if !slices.Contains(audit.Sources, o.Source) {
			continue
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// Rollback changes rows only if they still match the original operation's
// result. It creates a new operation and preserves all previous history.
func (s *Store) RollbackChange(ctx context.Context, id, actor uuid.UUID, reason string) error {
	u, err := BeginUnit(s.DB, ctx, true, actor, "rollback", reason)
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	rows, err := u.Tx.QueryContext(ctx, `SELECT table_name,parent_id,entity_id,before_data,after_data,restorable,action FROM audit.row_history WHERE change_id=$1 ORDER BY id`, id)
	if err != nil {
		return err
	}
	type reversal struct {
		row           Row
		before, after []byte
		restorable    bool
		action        string
	}
	changes := []reversal{}
	for rows.Next() {
		var c reversal
		if err := rows.Scan(&c.row.Table, &c.row.Parent, &c.row.ID, &c.before, &c.after, &c.restorable, &c.action); err != nil {
			rows.Close()
			return err
		}
		if !c.restorable {
			rows.Close()
			return ErrEvidenceOnly
		}
		if source := businessTables[c.row.Table]; source != "team" && source != "permissions" && source != "problem" && source != "blog" && source != "contest" {
			rows.Close()
			return ErrHistoryConflict
		}
		// The post row carries reversible pin/lock state. Keep the associated
		// operation rows as immutable moderation evidence when rolling it back.
		if c.row.Table == "content.operations" && c.action == "SetPostSettings" {
			continue
		}
		merged := false
		if c.row.Table == "problem.problems" {
			for i := range changes {
				if changes[i].row.Table == c.row.Table && changes[i].row.ID == c.row.ID {
					changes[i].after = c.after
					merged = true
					break
				}
			}
		}
		if !merged {
			changes = append(changes, c)
		}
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
		if c.row.Table == "domain.participants" {
			for _, raw := range []json.RawMessage{c.before, c.after} {
				if raw == nil {
					continue
				}
				var registered bool
				if json.Unmarshal(raw, &registered) != nil {
					return ErrEvidenceOnly
				}
			}
		}
		if c.row.Table == "domain.contests" && s.RestoreContest != nil {
			var err error
			c.before, c.after, err = s.RestoreContest(ctx, u.Tx, actor, c.row.ID, c.before, c.after, reason)
			if err != nil {
				return err
			}
		}
		if c.row.Table == "problem.problems" {
			if s.RestoreProblem == nil {
				return ErrHistoryConflict
			}
			if err := s.RestoreProblem(ctx, u.Tx, actor, c.row.ID, c.before, c.after, reason); err != nil {
				return err
			}
			continue
		}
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
