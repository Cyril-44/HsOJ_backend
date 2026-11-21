package store

import (
	"context"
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
	return `WITH relevant AS (SELECT DISTINCT change_id FROM audit.row_history WHERE table_name LIKE 'domain.%' OR table_name LIKE 'team.%' OR table_name LIKE 'contest.%' OR table_name LIKE 'problem.%' OR table_name LIKE 'content.%'), changes AS (SELECT change_id,actor_id,action,reason,min(occurred_at) AS occurred_at,count(*) AS rows,bool_and(restorable) AS restorable,jsonb_agg(DISTINCT ` + source + `) AS sources FROM audit.row_history WHERE change_id IN (SELECT change_id FROM relevant) GROUP BY change_id,actor_id,action,reason) `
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
