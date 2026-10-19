package auth

import (
	"database/sql"
	"github.com/google/uuid"
	"strings"
)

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
