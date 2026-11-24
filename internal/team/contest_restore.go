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
		if s.identities == nil || !s.identities.IsAdmin(actor) && !s.hasMemoryAdminPermission(ctx, actor, "admin.trash.manage") {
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

	allowed, permissionErr := HasAdminPermission(ctx, u.Tx, actor, "admin.trash.manage")
	if permissionErr != nil {
		return Contest{}, permissionErr
	}
	if !allowed {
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
	if _, err = u.Tx.ExecContext(ctx, `UPDATE contest.contests SET data=$2,deleted_at=NULL,updated_at=now() WHERE parent_id=$1 AND id=$3`, parent, after, id.String()); err != nil {
		return Contest{}, err
	}
	if err = u.Tx.Commit(); err != nil {
		return Contest{}, err
	}
	return contest, nil
}

func (s *Service) hasMemoryAdminPermission(ctx context.Context, actor uuid.UUID, permission string) bool {
	resolver, ok := s.identities.(interface {
		AdminPermissions(context.Context, uuid.UUID) ([]string, error)
	})
	if !ok {
		return false
	}
	permissions, err := resolver.AdminPermissions(ctx, actor)
	if err != nil {
		return false
	}
	for _, code := range permissions {
		if code == permission {
			return true
		}
	}
	return false
}
