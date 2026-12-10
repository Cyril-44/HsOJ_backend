package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
)

// A unit reads and writes entity rows for one business operation. It never
// keeps business rows between operations.
type Unit struct {
	Tx     *sql.Tx
	ctx    context.Context
	before map[string]Row
}

type Row struct {
	Table  string
	Parent string
	ID     string
	Raw    json.RawMessage
}

var businessTables = map[string]string{
	"translate.tasks": "problem", "translate.config": "admin",
	"team.teams": "team", "team.members": "team", "team.blacklists": "team", "team.invites": "team", "team.join_requests": "team", "team.user_overrides": "permissions", "auth.user_overrides": "permissions",
	"contest.contests": "contest", "contest.participants": "contest",
	"problem.banks": "problem", "problem.types": "problem", "problem.tags": "problem", "problem.problems": "problem",
	"content.posts": "blog", "content.post_revisions": "blog", "content.comments": "blog", "content.comment_revisions": "blog", "content.discussions": "blog", "content.discussion_revisions": "blog", "content.floors": "blog", "content.floor_revisions": "blog", "content.operations": "blog",
	"judge.submissions": "submission", "judge.revisions": "submission", "judge.jobs": "submission", "judge.artifacts": "submission", "judge.idempotency": "submission", "judge.outbox": "submission", "judge.sample_results": "submission",
}

func tableName(table string) string {
	if _, ok := businessTables[table]; !ok {
		panic("unknown business table: " + table)
	}
	p := strings.Split(table, ".")
	return `"` + p[0] + `"."` + p[1] + `"`
}
func rowKey(r Row) string { return r.Table + "\x00" + r.Parent + "\x00" + r.ID }

// LockWrites joins the same write ordering as BeginUnit after a transaction
// has staged exclusively new rows. It must be taken before rechecking rights
// and publishing those rows.
func LockWrites(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, writeLockID)
	return err
}

const writeLockID int64 = 742103

func BeginUnit(db *sql.DB, ctx context.Context, write bool, actor uuid.UUID, action, reason string) (*Unit, error) {
	isolation := sql.LevelRepeatableRead
	if write {
		isolation = sql.LevelReadCommitted
	}
	// Waiting writers must release their pool connection. The winning writer
	// reads auth/domain facts through other repositories, so a blocking advisory
	// lock can consume the entire pool and prevent that writer from committing.
	for {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: isolation, ReadOnly: !write})
		if err != nil {
			return nil, err
		}
		locked := !write
		if write {
			if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1)`, writeLockID).Scan(&locked); err != nil {
				tx.Rollback()
				return nil, err
			}
		}
		if locked {
			return &Unit{Tx: tx, ctx: ctx, before: map[string]Row{}}, nil
		}
		tx.Rollback()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}

}

// Load scopes an aggregate by its parent or ID. Empty scope is a table query
// for directories; callers do not load unrelated entity histories.
func (u *Unit) Load(table string, scope string) ([]Row, error) {
	return u.loadRows(table, "($1='' OR parent_id=$1 OR id=$1)", scope)
}

// LoadChildren uses the parent portion of the aggregate primary key.
func (u *Unit) LoadChildren(table, parent string) ([]Row, error) {
	return u.loadRows(table, "parent_id=$1", parent)
}

func (u *Unit) loadRows(table, predicate, scope string) ([]Row, error) {
	rows, err := u.Tx.QueryContext(u.ctx, `SELECT parent_id,id,data FROM `+tableName(table)+` WHERE deleted_at IS NULL AND `+predicate+` ORDER BY parent_id,id`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Row{}
	for rows.Next() {
		r := Row{Table: table}
		if err := rows.Scan(&r.Parent, &r.ID, &r.Raw); err != nil {
			return nil, err
		}
		u.before[rowKey(r)] = r
		out = append(out, r)
	}
	return out, rows.Err()
}

// LoadOne tracks only the exact row that will be updated by this operation.
func (u *Unit) LoadOne(table, parent, id string) (Row, error) {
	r := Row{Table: table, Parent: parent, ID: id}
	err := u.Tx.QueryRowContext(u.ctx, `SELECT data FROM `+tableName(table)+` WHERE parent_id=$1 AND id=$2 AND deleted_at IS NULL`, parent, id).Scan(&r.Raw)
	if err == nil {
		u.before[rowKey(r)] = r
	}
	return r, err
}

// Ignore leaves a queried row outside this operation untouched.
func (u *Unit) Ignore(r Row) { delete(u.before, rowKey(r)) }

func DecodeRow[T any](r Row) (T, error) {
	var out T
	err := json.Unmarshal(r.Raw, &out)
	return out, err
}
func NewRow(table, parent, id string, data any) Row {
	raw, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	return Row{Table: table, Parent: parent, ID: id, Raw: raw}
}

func equalJSON(a, b []byte) bool {
	var first, second any
	decode := func(raw []byte, into *any) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		return d.Decode(into)
	}
	if decode(a, &first) != nil || decode(b, &second) != nil {
		return bytes.Equal(a, b)
	}
	aa, _ := json.Marshal(first)
	bb, _ := json.Marshal(second)
	return bytes.Equal(aa, bb)
}

func (u *Unit) Save(rows []Row) error {
	if err := u.SaveWithinTransaction(rows); err != nil {
		return err
	}
	return u.Tx.Commit()
}

// SaveWithinTransaction writes current rows without committing. Callers with
// dedicated immutable history can insert that history in the same transaction.
func (u *Unit) SaveWithinTransaction(rows []Row) error {
	after := map[string]Row{}
	for _, r := range rows {
		after[rowKey(r)] = r
	}
	for key, r := range after {
		old, exists := u.before[key]
		if exists && equalJSON(old.Raw, r.Raw) {
			continue
		}
		if _, err := u.Tx.ExecContext(u.ctx, `INSERT INTO `+tableName(r.Table)+`(parent_id,id,data) VALUES($1,$2,$3) ON CONFLICT(parent_id,id) DO UPDATE SET data=EXCLUDED.data,deleted_at=NULL,updated_at=now()`, r.Parent, r.ID, r.Raw); err != nil {
			return err
		}
	}
	for key, r := range u.before {
		if _, exists := after[key]; exists {
			continue
		}
		if _, err := u.Tx.ExecContext(u.ctx, `UPDATE `+tableName(r.Table)+` SET deleted_at=now(),updated_at=now() WHERE parent_id=$1 AND id=$2`, r.Parent, r.ID); err != nil {
			return err
		}
	}
	return nil
}

// InsertNewRows appends new rows in a caller-owned transaction. A duplicate
// key aborts the transaction; callers retry from the durable batch state.
func InsertNewRows(ctx context.Context, tx *sql.Tx, rows []Row) error {
	type columns struct{ parents, ids, data []string }
	tables := make(map[string]*columns)
	for _, r := range rows {
		c := tables[r.Table]
		if c == nil {
			c = &columns{}
			tables[r.Table] = c
		}
		c.parents = append(c.parents, r.Parent)
		c.ids = append(c.ids, r.ID)
		c.data = append(c.data, string(r.Raw))
	}
	for name, c := range tables {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+tableName(name)+` (parent_id,id,data)
		SELECT parent,id,value::jsonb FROM unnest($1::text[],$2::text[],$3::text[]) v(parent,id,value)`, c.parents, c.ids, c.data); err != nil {
			return err
		}
	}
	return nil
}
