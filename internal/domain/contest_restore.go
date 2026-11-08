package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

// RestoreDeletedContest restores a soft-deleted contest for a platform admin.
// The existing contest row is updated so its history, ACL, participants, and
// invitations remain attached to the same contest.
func (s *Service) RestoreDeletedContest(ctx context.Context, actor, id uuid.UUID, reason string) (Contest, error) {
	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return Contest{}, ErrInvalidInput
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.identities == nil || !s.identities.IsAdmin(actor) {
			return Contest{}, ErrForbidden
		}
		c, ok := s.contests[id]
		if !ok || c.DeletedAt == nil {
			return Contest{}, ErrContestNotFound
		}
		c.DeletedAt = nil
		return *c, nil
	}

	u, err := store.BeginUnit(s.db, ctx, true, actor, "RestoreDeletedContest", reason)
	if err != nil {
		return Contest{}, err
	}
	defer u.Tx.Rollback()

	var isAdmin bool
	if err = u.Tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auth.users WHERE id=$1 AND is_active AND role='admin')`, actor).Scan(&isAdmin); err != nil {
		return Contest{}, err
	}
	if !isAdmin {
		return Contest{}, ErrForbidden
	}

	var parent string
	var raw []byte
	var deletedAt sql.NullTime
	if err = u.Tx.QueryRowContext(ctx, `SELECT parent_id,data,deleted_at FROM domain.contests WHERE id=$1 FOR UPDATE`, id).Scan(&parent, &raw, &deletedAt); err != nil {
		if err == sql.ErrNoRows {
			return Contest{}, ErrContestNotFound
		}
		return Contest{}, err
	}
	var contest Contest
	if err = json.Unmarshal([]byte(raw), &contest); err != nil {
		return Contest{}, err
	}
	// Contest deletions have historically been stored in the JSON payload;
	// generic trash operations instead set the table's deleted_at column.
	if !deletedAt.Valid && contest.DeletedAt == nil {
		return Contest{}, ErrContestNotFound
	}
	contest.DeletedAt = nil
	after, err := json.Marshal(contest)
	if err != nil {
		return Contest{}, err
	}
	changeID := uuid.New()
	if _, err = u.Tx.ExecContext(ctx, `UPDATE domain.contests SET data=$2,deleted_at=NULL,updated_at=now() WHERE parent_id=$1 AND id=$3`, parent, after, id.String()); err != nil {
		return Contest{}, err
	}
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO audit.row_history(change_id,table_name,parent_id,entity_id,before_data,after_data,actor_id,action,reason,restorable) VALUES($1,'domain.contests',$2,$3,$4,$5,$6,'RestoreDeletedContest',$7,true)`, changeID, parent, id.String(), raw, after, actor, reason); err != nil {
		return Contest{}, err
	}
	detail, _ := json.Marshal(map[string]any{"changeId": changeID, "before": json.RawMessage(raw), "after": json.RawMessage(after)})
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) VALUES($1,'contest','RestoreDeletedContest',$2,'domain.contests',$3,'RestoreDeletedContest domain.contests',$4,$5)`, uuid.New(), actor, id.String(), reason, detail); err != nil {
		return Contest{}, err
	}
	if err = u.Tx.Commit(); err != nil {
		return Contest{}, err
	}
	return contest, nil
}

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
