package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/google/uuid"
	"hsoj/internal/store"
)

func (s *Service) RestoreContestAudit(ctx context.Context, tx *sql.Tx, actor uuid.UUID, id string, before, after json.RawMessage, reason string) (json.RawMessage, json.RawMessage, error) {
	var currentRaw []byte
	var hidden sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT data,deleted_at FROM domain.contests WHERE id=$1 FOR UPDATE`, id).Scan(&currentRaw, &hidden); err != nil {
		return nil, nil, err
	}
	var current, previous, saved Contest
	if json.Unmarshal(currentRaw, &current) != nil {
		return nil, nil, store.ErrHistoryConflict
	}
	if after == nil {
		if !hidden.Valid || before == nil || json.Unmarshal(before, &previous) != nil || previous.CreatedBy != current.CreatedBy {
			return nil, nil, store.ErrHistoryConflict
		}
		if previous.ACLRevisionID == uuid.Nil {
			return nil, nil, store.ErrEvidenceOnly
		}
		previous.ACLRevisionID = current.ACLRevisionID
		out, err := json.Marshal(previous)
		return out, nil, err
	}
	if hidden.Valid || json.Unmarshal(after, &saved) != nil {
		return nil, nil, store.ErrHistoryConflict
	}
	if saved.ACLRevisionID == uuid.Nil {
		return nil, nil, store.ErrEvidenceOnly
	}

	if before == nil {
		a, _ := json.Marshal(saved)
		b, _ := json.Marshal(current)
		if string(a) != string(b) {
			return nil, nil, store.ErrHistoryConflict
		}
		return nil, currentRaw, nil
	}
	if json.Unmarshal(before, &previous) != nil {
		return nil, nil, store.ErrHistoryConflict
	}
	if previous.ACLRevisionID == uuid.Nil {
		return nil, nil, store.ErrEvidenceOnly
	}
	if previous.CreatedBy != current.CreatedBy {
		return nil, nil, store.ErrHistoryConflict
	}
	if previous.ACLRevisionID != saved.ACLRevisionID {
		if current.ACLRevisionID != saved.ACLRevisionID {
			return nil, nil, store.ErrHistoryConflict
		}
		items, err := readContestACLEntries(tx, previous.ACLRevisionID)
		if err != nil {
			return nil, nil, err
		}
		if err = InitializeContestACL(ctx, tx, &current, actor, items, reason); err != nil {
			return nil, nil, err
		}
		out, err := json.Marshal(current)
		return out, currentRaw, err
	}
	saved.ACLRevisionID = current.ACLRevisionID
	a, _ := json.Marshal(saved)
	b, _ := json.Marshal(current)
	if string(a) != string(b) {
		return nil, nil, store.ErrHistoryConflict
	}
	previous.ACLRevisionID = current.ACLRevisionID
	out, err := json.Marshal(previous)
	return out, currentRaw, err
}
