package auth

import (
	"database/sql"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// AdminSetPassword never records plaintext or password hashes in audit details.
// Password history remains in the existing protected account row audit trail.
func (s *Service) AdminSetPassword(actor, target uuid.UUID, password, reason string) error {
	if !s.IsAdmin(actor) || actor == target {
		return ErrUnauthorized
	}
	if validatePassword(password) != nil || strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return ErrInvalidProfile
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if s.db != nil {
		_, err = s.sqlMutateAccount(target, func(x *account, tx *sql.Tx) error {
			x.hash = hash
			return revokeUserSessions(tx, target)
		}, accountChange{actor, "password_reset", reason})
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.accountByIDLocked(target)
	if x == nil {
		return ErrUnauthorized
	}
	x.hash = hash
	s.revokeRefreshLocked(target)
	return nil
}

type accountChange struct {
	Actor          uuid.UUID
	Action, Reason string
}

func (s *Service) AdminSetRole(actor, target uuid.UUID, role, reason string) error {
	if !s.IsAdmin(actor) || actor == target {
		return ErrUnauthorized
	}
	if role != "user" && role != "moderator" && role != "admin" || strings.TrimSpace(reason) == "" {
		return ErrInvalidProfile
	}
	if s.db == nil {
		return s.SetRole(target, role)
	}
	_, err := s.sqlMutateAccount(target, func(x *account, _ *sql.Tx) error { x.user.Role = role; return nil }, accountChange{actor, "role_change", reason})
	return err
}
func (s *Service) AdminSetActive(actor, target uuid.UUID, active bool, reason string) error {
	if !s.IsAdmin(actor) || actor == target {
		return ErrUnauthorized
	}
	if strings.TrimSpace(reason) == "" {
		return ErrInvalidProfile
	}
	if s.db == nil {
		return s.SetActive(target, active)
	}
	_, err := s.sqlMutateAccount(target, func(x *account, tx *sql.Tx) error {
		x.user.IsActive = active
		if !active {
			return revokeUserSessions(tx, target)
		}
		return nil
	}, accountChange{actor, "account_state", reason})
	return err
}
