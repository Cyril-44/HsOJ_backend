package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// RequestEvent records one opted-in HTTP operation without request payloads.
type RequestEvent struct {
	ID          uuid.UUID      `json:"id"`
	OperationID string         `json:"operationId"`
	Type        string         `json:"type"`
	Detail      map[string]any `json:"detail"`
	ActorID     *uuid.UUID     `json:"actorId,omitempty"`
	StatusCode  *int           `json:"statusCode,omitempty"`
	OccurredAt  time.Time      `json:"occurredAt"`
	RequestID   *string        `json:"requestId,omitempty"`
}

type Settings struct {
	Enabled    map[string]bool `json:"enabled"`
	RevisionNo int64           `json:"revisionNo"`
}

type RequestFilter struct {
	OperationIDs  []string
	ActorIDs      []string
	StatusCodes   []int
	StatusClasses []int
	From, To      *time.Time
}

func InsertRequestEvent(ctx context.Context, db *sql.DB, event RequestEvent) error {
	if event.ID == uuid.Nil {
		event.ID = uuid.New()
	}
	if event.OccurredAt.IsZero() {
		event.OccurredAt = time.Now().UTC()
	}
	if event.Detail == nil {
		event.Detail = map[string]any{}
	}
	detail, err := json.Marshal(event.Detail)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO audit.request_events(id,operation_id,type,detail,actor_id,status_code,occurred_at,request_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, event.ID, event.OperationID, event.Type, detail, event.ActorID, event.StatusCode, event.OccurredAt, event.RequestID)
	return err
}

func LoadSettings(ctx context.Context, db *sql.DB, defaults map[string]bool) (Settings, error) {
	var out Settings
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT enabled,revision_no FROM audit.log_settings WHERE singleton=true`).Scan(&raw, &out.RevisionNo)
	if err == sql.ErrNoRows {
		return Settings{Enabled: cloneEnabled(defaults), RevisionNo: 0}, nil
	}
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(raw, &out.Enabled); err != nil {
		return out, err
	}
	merged := cloneEnabled(defaults)
	for id := range defaults {
		if enabled, ok := out.Enabled[id]; ok {
			merged[id] = enabled
		}
	}
	out.Enabled = merged
	return out, nil
}

// EnsureSettings creates the single mutable settings row on fresh databases.
func EnsureSettings(ctx context.Context, db *sql.DB, defaults map[string]bool) error {
	raw, err := json.Marshal(defaults)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO audit.log_settings(singleton,enabled,revision_no) VALUES(true,$1,1) ON CONFLICT(singleton) DO NOTHING`, raw)
	return err
}

func UpdateSettings(ctx context.Context, db *sql.DB, settings Settings, expected int64) (Settings, bool, error) {
	raw, err := json.Marshal(settings.Enabled)
	if err != nil {
		return Settings{}, false, err
	}
	if expected == 0 {
		res, err := db.ExecContext(ctx, `INSERT INTO audit.log_settings(singleton,enabled,revision_no) VALUES(true,$1,1) ON CONFLICT(singleton) DO NOTHING`, raw)
		if err != nil {
			return Settings{}, false, err
		}
		n, _ := res.RowsAffected()
		if n == 1 {
			settings.RevisionNo = 1
			return settings, true, nil
		}
	} else {
		res, err := db.ExecContext(ctx, `UPDATE audit.log_settings SET enabled=$1,revision_no=revision_no+1,updated_at=now() WHERE singleton=true AND revision_no=$2`, raw, expected)
		if err != nil {
			return Settings{}, false, err
		}
		n, _ := res.RowsAffected()
		if n == 1 {
			settings.RevisionNo = expected + 1
			return settings, true, nil
		}
	}
	return Settings{}, false, nil
}

func QueryRequestEvents(ctx context.Context, db *sql.DB, filter RequestFilter, page, size int) ([]RequestEvent, int, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 50
	}
	if size > 200 {
		size = 200
	}
	operationIDs := filter.OperationIDs
	if operationIDs == nil {
		operationIDs = []string{}
	}
	actorIDs := filter.ActorIDs
	if actorIDs == nil {
		actorIDs = []string{}
	}
	statusCodes := filter.StatusCodes
	if statusCodes == nil {
		statusCodes = []int{}
	}
	statusClasses := filter.StatusClasses
	if statusClasses == nil {
		statusClasses = []int{}
	}
	ops, _ := json.Marshal(operationIDs)
	actors, _ := json.Marshal(actorIDs)
	codes, _ := json.Marshal(statusCodes)
	classes, _ := json.Marshal(statusClasses)
	args := []any{string(ops), string(actors), filter.From, filter.To, string(codes), string(classes)}
	where := `WHERE ($1::jsonb='[]' OR operation_id IN (SELECT jsonb_array_elements_text($1::jsonb))) AND ($2::jsonb='[]' OR actor_id::text IN (SELECT jsonb_array_elements_text($2::jsonb))) AND ($3::timestamptz IS NULL OR occurred_at >= $3) AND ($4::timestamptz IS NULL OR occurred_at < $4) AND (($5::jsonb='[]' AND $6::jsonb='[]') OR (status_code IS NOT NULL AND (status_code IN (SELECT value::int FROM jsonb_array_elements_text($5::jsonb)) OR (status_code / 100) IN (SELECT value::int FROM jsonb_array_elements_text($6::jsonb)))))`
	var total int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit.request_events `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(ctx, `SELECT id,operation_id,type,detail,actor_id,status_code,occurred_at,request_id FROM audit.request_events `+where+` ORDER BY occurred_at DESC,id DESC LIMIT $7 OFFSET $8`, append(args, size, (page-1)*size)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []RequestEvent{}
	for rows.Next() {
		var e RequestEvent
		var detail []byte
		var actor uuid.NullUUID
		var status sql.NullInt64
		var requestID sql.NullString
		if err := rows.Scan(&e.ID, &e.OperationID, &e.Type, &detail, &actor, &status, &e.OccurredAt, &requestID); err != nil {
			return nil, 0, err
		}
		if status.Valid {
			code := int(status.Int64)
			e.StatusCode = &code
		}
		if requestID.Valid {
			id := requestID.String
			e.RequestID = &id
		}
		if actor.Valid {
			e.ActorID = &actor.UUID
		}
		if len(detail) > 0 {
			if err := json.Unmarshal(detail, &e.Detail); err != nil {
				return nil, 0, err
			}
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}

func cloneEnabled(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
