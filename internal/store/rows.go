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

// A unit reads entity rows for one business operation and commits changed rows
// and their history together. It never keeps business rows between operations.
type Unit struct {
	EvidenceOnly   bool
	Tx             *sql.Tx
	ctx            context.Context
	changeID       uuid.UUID
	actor          uuid.UUID
	action, reason string
	before         map[string]Row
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

var noGenericHistory = map[string]bool{
	"team.teams": true, "team.members": true, "team.blacklists": true,
	"team.invites": true, "team.join_requests": true, "team.user_overrides": true,
	"auth.user_overrides": true, "contest.contests": true, "contest.participants": true,
}

func tableName(table string) string {
	if _, ok := businessTables[table]; !ok {
		panic("unknown business table: " + table)
	}
	p := strings.Split(table, ".")
	return `"` + p[0] + `"."` + p[1] + `"`
}
func rowKey(r Row) string { return r.Table + "\x00" + r.Parent + "\x00" + r.ID }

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
			if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(742103)`).Scan(&locked); err != nil {
				tx.Rollback()
				return nil, err
			}
		}
		if locked {
			return &Unit{Tx: tx, ctx: ctx, changeID: uuid.New(), actor: actor, action: action, reason: reason, before: map[string]Row{}}, nil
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
	rows, err := u.Tx.QueryContext(u.ctx, `SELECT parent_id,id,data FROM `+tableName(table)+` WHERE deleted_at IS NULL AND ($1='' OR parent_id=$1 OR id=$1) ORDER BY parent_id,id`, scope)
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

// SaveWithinTransaction writes current rows and generic history without
// committing. Callers with dedicated immutable history can insert that
// history in the same transaction before committing it.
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
		if !noGenericHistory[r.Table] {
			if err := u.record(old, r, !exists, false); err != nil {
				return err
			}
		}
	}
	for key, r := range u.before {
		if _, exists := after[key]; exists {
			continue
		}
		if _, err := u.Tx.ExecContext(u.ctx, `UPDATE `+tableName(r.Table)+` SET deleted_at=now(),updated_at=now() WHERE parent_id=$1 AND id=$2`, r.Parent, r.ID); err != nil {
			return err
		}
		if !noGenericHistory[r.Table] {
			if err := u.record(r, Row{Table: r.Table, Parent: r.Parent, ID: r.ID}, false, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (u *Unit) record(before, after Row, created, hidden bool) error {
	var old, newData any
	if !created {
		old = json.RawMessage(before.Raw)
	}
	if !hidden {
		newData = json.RawMessage(after.Raw)
	}
	_, err := u.Tx.ExecContext(u.ctx, `INSERT INTO audit.row_history(change_id,table_name,parent_id,entity_id,before_data,after_data,actor_id,action,reason,restorable) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, u.changeID, after.Table, after.Parent, after.ID, old, newData, u.actor, u.action, u.reason, !u.EvidenceOnly)
	if err != nil {
		return err
	}
	return nil
}
