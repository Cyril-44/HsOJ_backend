package problem

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"
)

type TransferOwnershipInput struct {
	ExpectedProblemID uuid.UUID `json:"expectedProblemId"`
	ExpectedOwnerID   uuid.UUID `json:"expectedOwnerId"`
	ExpectedRevision  *int      `json:"expectedRevision"`
	NewOwnerID        uuid.UUID `json:"newOwnerId"`
	Reason            string    `json:"reason"`
}

// TransferOwnership moves only the current author. Restoring an ACL copies
// grants and download policy, never the transfer recorded on that revision.
func (s *Service) TransferOwnership(actor uuid.UUID, slug string, in TransferOwnershipInput) (ACLRevision, error) {
	if s.db != nil {
		var result ACLRevision
		err := s.runDatabase(slug, actor, true, "TransferOwnership", in.Reason, func(rows *Service) error {
			var err error
			result, err = rows.TransferOwnership(actor, slug, in)
			return err
		})
		return result, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.authorizeTransfer(actor, in.NewOwnerID); err != nil {
		return ACLRevision{}, err
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if in.ExpectedProblemID == uuid.Nil || in.ExpectedOwnerID == uuid.Nil || in.NewOwnerID == uuid.Nil ||
		in.ExpectedRevision == nil || *in.ExpectedRevision < 0 || in.Reason == "" || !validRevisionReason(in.Reason) {
		return ACLRevision{}, ErrInvalidInput
	}
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil {
		return ACLRevision{}, ErrNotFound
	}
	if p.ID != in.ExpectedProblemID {
		return ACLRevision{}, ErrProblemIdentityChanged
	}
	if p.OwnerID != in.ExpectedOwnerID || p.aclVersion() != *in.ExpectedRevision {
		return ACLRevision{}, ErrRevisionConflict
	}
	if p.OwnerID == in.NewOwnerID {
		return ACLRevision{}, ErrInvalidInput
	}
	p.appendACL(actor, in.Reason)
	transfer := &p.aclHistory[len(p.aclHistory)-1]
	transfer.PreviousOwnerID, transfer.NewOwnerID = &in.ExpectedOwnerID, &in.NewOwnerID
	p.OwnerID, p.UpdatedAt = in.NewOwnerID, transfer.CreatedAt
	return *transfer, nil
}

func (s *Service) authorizeTransfer(actor, recipient uuid.UUID) error {
	if tx := s.transaction; tx != nil {
		// Keep both accounts eligible until the transaction commits.
		var id uuid.UUID
		err := tx.QueryRow(`SELECT id FROM auth.users WHERE id=$1 AND is_site_owner AND role='admin' AND is_active FOR SHARE`, actor).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnauthorized
		}
		if err != nil {
			return err
		}
		err = tx.QueryRow(`SELECT id FROM auth.users WHERE id=$1 AND is_active FOR SHARE`, recipient).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidInput
		}
		return err
	}
	users, ok := s.identities.(interface {
		IsSiteOwner(uuid.UUID) bool
		IsActiveUser(uuid.UUID) bool
	})
	if !ok || !users.IsSiteOwner(actor) {
		return ErrUnauthorized
	}
	if !users.IsActiveUser(recipient) {
		return ErrInvalidInput
	}
	return nil
}
