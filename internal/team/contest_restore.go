package team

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
		c.DeletedBy = nil
		c.DeletedReason = ""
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
	if err = u.Tx.QueryRowContext(ctx, `SELECT parent_id,data,deleted_at FROM contest.contests WHERE id=$1 FOR UPDATE`, id).Scan(&parent, &raw, &deletedAt); err != nil {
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
	contest.DeletedBy = nil
	contest.DeletedReason = ""
	after, err := json.Marshal(contest)
	if err != nil {
		return Contest{}, err
	}
	changeID := uuid.New()
	if _, err = u.Tx.ExecContext(ctx, `UPDATE contest.contests SET data=$2,deleted_at=NULL,updated_at=now() WHERE parent_id=$1 AND id=$3`, parent, after, id.String()); err != nil {
		return Contest{}, err
	}
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO audit.row_history(change_id,table_name,parent_id,entity_id,before_data,after_data,actor_id,action,reason,restorable) VALUES($1,'contest.contests',$2,$3,$4,$5,$6,'RestoreDeletedContest',$7,true)`, changeID, parent, id.String(), raw, after, actor, reason); err != nil {
		return Contest{}, err
	}
	if err = u.Tx.Commit(); err != nil {
		return Contest{}, err
	}
	return contest, nil
}
