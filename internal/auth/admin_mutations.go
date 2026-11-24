package auth

import (
	"context"
	"database/sql"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"hsoj/internal/team"
)

// AdminSetPassword never records plaintext or password hashes in audit details.
// Password history remains in the existing protected account row audit trail.
func (s *Service) AdminSetPassword(actor, target uuid.UUID, password, reason string) error {
	if actor == target {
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
			if err := authorizeAccountMutationTx(tx, actor, target, x.user.Role, true); err != nil {
				return err
			}
			x.hash = hash
			return revokeUserSessions(tx, target)
		}, accountChange{actor, "password_reset", reason})
		return err
	}
	if !s.IsAdmin(actor) {
		return ErrUnauthorized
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
	if role != "user" && role != "moderator" || strings.TrimSpace(reason) == "" {
		return ErrInvalidProfile
	}
	if s.db == nil {
		return s.SetRole(target, role)
	}
	_, err := s.sqlMutateAccount(target, func(x *account, tx *sql.Tx) error {
		if err := authorizeAccountMutationTx(tx, actor, target, x.user.Role, false); err != nil {
			return err
		}
		x.user.Role = role
		return nil
	}, accountChange{actor, "role_change", reason})
	return err
}
func (s *Service) AdminSetActive(actor, target uuid.UUID, active bool, reason string) error {
	if actor == target {
		return ErrUnauthorized
	}
	if strings.TrimSpace(reason) == "" {
		return ErrInvalidProfile
	}
	if s.db == nil {
		if !s.IsAdmin(actor) {
			return ErrUnauthorized
		}
		return s.SetActive(target, active)
	}
	_, err := s.sqlMutateAccount(target, func(x *account, tx *sql.Tx) error {
		if err := authorizeAccountMutationTx(tx, actor, target, x.user.Role, true); err != nil {
			return err
		}
		x.user.IsActive = active
		if !active {
			return revokeUserSessions(tx, target)
		}
		return nil
	}, accountChange{actor, "account_state", reason})
	return err
}

// authorizeAccountMutationTx rechecks the actor and target in the account
// mutation transaction. Moderators can affect only ordinary user accounts.
func authorizeAccountMutationTx(tx *sql.Tx, actor, target uuid.UUID, targetRole string, allowModerator bool) error {
	role, active, mask, err := team.ResolveAdminPermissionState(context.Background(), tx, actor)
	if err != nil {
		if err == sql.ErrNoRows {
			return ErrForbidden
		}
		return err
	}
	if !active || actor == target {
		return ErrForbidden
	}
	if role == "admin" {
		return nil
	}
	if !allowModerator || role != "moderator" || targetRole != "user" {
		return ErrForbidden
	}
	if mask&team.PermAdminUsersManage == 0 {
		return ErrForbidden
	}
	return nil
}
