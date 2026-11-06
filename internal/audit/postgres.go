package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

func NewWithDB(db *sql.DB) *Service { return &Service{db: db} }

// InsertTx appends an audit event using the caller's transaction. Request
// flows that issue credentials use it so a failed audit write rolls back the
// corresponding session or account mutation before anything is returned.
func InsertTx(ctx context.Context, tx *sql.Tx, event Event) error {
	if event.ID == uuid.Nil {
		event.ID = uuid.New()
	}
	if event.OccurredAt.IsZero() {
		event.OccurredAt = time.Now().UTC()
	}
	raw, err := json.Marshal(event.Detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail,occurred_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		event.ID, event.Source, event.Action, event.ActorID, event.TargetType, event.TargetID, event.Summary, event.Reason, raw, event.OccurredAt)
	return err
}

func (s *Service) insert(source, action string, actor uuid.UUID, targetType, targetID, summary, reason string, detail map[string]any) {
	raw, err := json.Marshal(detail)
	if err != nil {
		panic(err)
	}
	_, err = s.db.Exec(`INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail,occurred_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, uuid.New(), source, action, actor, targetType, targetID, summary, reason, raw, time.Now().UTC())
	if err != nil {
		panic(err)
	}
}

func (s *Service) querySQL(filter Filter, page, pageSize int) ([]Event, int) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}
	args := filter.Args()
	where := "WHERE " + filter.SQLPredicate("source")
	var total int
	if err := s.db.QueryRow(`SELECT count(*) FROM audit.events `+where, args...).Scan(&total); err != nil {
		panic(err)
	}
	rows, err := s.db.Query(`SELECT id,source,action,actor_id,target_type,target_id,summary,reason,detail,occurred_at FROM audit.events `+where+` ORDER BY occurred_at DESC,id DESC LIMIT $7 OFFSET $8`, append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var detail []byte
		if err := rows.Scan(&e.ID, &e.Source, &e.Action, &e.ActorID, &e.TargetType, &e.TargetID, &e.Summary, &e.Reason, &detail, &e.OccurredAt); err != nil {
			panic(err)
		}
		if len(detail) > 0 {
			if err := json.Unmarshal(detail, &e.Detail); err != nil {
				panic(err)
			}
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out, total
}

func (s *Service) actionOptionsSQL() []ActionOption {
	rows, err := s.db.Query(`SELECT DISTINCT source,action FROM audit.events ORDER BY source,action`)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	out := []ActionOption{}
	for rows.Next() {
		var o ActionOption
		if err := rows.Scan(&o.Source, &o.Action); err != nil {
			panic(err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out
}
