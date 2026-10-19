package audit

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
)

func NewWithDB(db *sql.DB) *Service { return &Service{db: db} }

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

func (s *Service) querySQL(sources []string, page, pageSize int) ([]Event, int) {
	filter := []string{}
	for _, source := range sources {
		if value := strings.ToLower(strings.TrimSpace(source)); value != "" {
			filter = append(filter, value)
		}
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}
	raw, err := json.Marshal(filter)
	if err != nil {
		panic(err)
	}
	where := `WHERE ($1::jsonb='[]'::jsonb OR source IN (SELECT jsonb_array_elements_text($1::jsonb)))`
	var total int
	if err := s.db.QueryRow(`SELECT count(*) FROM audit.events `+where, raw).Scan(&total); err != nil {
		panic(err)
	}
	rows, err := s.db.Query(`SELECT id,source,action,actor_id,target_type,target_id,summary,reason,detail,occurred_at FROM audit.events `+where+` ORDER BY occurred_at DESC,id DESC LIMIT $2 OFFSET $3`, raw, pageSize, (page-1)*pageSize)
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
		if err := json.Unmarshal(detail, &e.Detail); err != nil {
			panic(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out, total
}
