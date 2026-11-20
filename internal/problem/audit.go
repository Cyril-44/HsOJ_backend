package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"hsoj/internal/store"
)

type auditHead struct {
	Current   uuid.UUID  `json:"currentRevisionId"`
	Published uuid.UUID  `json:"publishedRevisionId,omitempty"`
	ACL       uuid.UUID  `json:"aclRevisionId,omitempty"`
	DeletedAt *time.Time `json:"deletedAt,omitempty"`
}

// RestoreAudit participates in the administrator's operation transaction. It
// restores content as a fresh draft and permissions as a separate ACL revision.
func (s *Service) RestoreAudit(ctx context.Context, tx *sql.Tx, actor uuid.UUID, entity string, before, after json.RawMessage, reason string) error {
	var old, result auditHead
	if len(before) > 0 {
		if err := json.Unmarshal(before, &old); err != nil {
			return err
		}
	}
	if err := json.Unmarshal(after, &result); err != nil {
		return err
	}
	var slug string
	if err := tx.QueryRowContext(ctx, `SELECT slug FROM problem.problems WHERE id=$1`, entity).Scan(&slug); err != nil {
		return err
	}
	bound := &Service{db: s.db, transaction: tx}
	return bound.runDatabase(slug, actor, true, "RestoreAudit", reason, func(next *Service) error {
		p := next.problemBySlugLocked(slug)
		if p == nil || !next.canLocked(actor, p, PermissionManage) {
			return ErrNotFound
		}
		contentChanged := old.Current != result.Current
		aclChanged := old.ACL != result.ACL
		if contentChanged && p.CurrentRevisionID != result.Current || aclChanged && p.aclRevisionID != result.ACL {
			return store.ErrHistoryConflict
		}
		if contentChanged {
			if p.DeletedAt != nil && (next.identities == nil || !next.identities.IsAdmin(actor)) {
				return ErrUnauthorized
			}
			if old.Current == uuid.Nil {
				return next.DeleteProblem(actor, slug, reason)
			}
			p.DeletedAt = nil
			if _, err := next.RestoreEditor(actor, slug, old.Current, p.Current().RevisionNo, nil, reason); err != nil {
				return err
			}
			if old.DeletedAt != nil {
				err := next.DeleteProblem(actor, slug, reason)
				if err != nil {
					return err
				}
			}
		}
		if aclChanged {
			if old.ACL == uuid.Nil {
				p.grants = []Grant{}
				p.testdataDownloadsEnabled = false
				p.appendACL(actor, reason)
			} else {
				target, err := readACL(tx, p.ID, old.ACL)
				if err != nil {
					return err
				}
				p.grants = cloneGrants(target.Items)
				p.testdataDownloadsEnabled = target.TestdataDownloadsEnabled
				p.appendACL(actor, reason)
			}
		}
		return nil
	})
}
