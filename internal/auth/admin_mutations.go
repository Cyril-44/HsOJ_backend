package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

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
			if err := authorizeAccountMutationTx(tx, actor, x.user, true); err != nil {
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
	if x.user.IsSiteOwner {
		return ErrForbidden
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
		if s.IsSiteOwner(target) {
			return ErrForbidden
		}
		return s.SetRole(target, role)
	}
	_, err := s.sqlMutateAccount(target, func(x *account, tx *sql.Tx) error {
		if err := authorizeAccountMutationTx(tx, actor, x.user, false); err != nil {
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
		if s.IsSiteOwner(target) {
			return ErrForbidden
		}
		return s.SetActive(target, active)
	}
	_, err := s.sqlMutateAccount(target, func(x *account, tx *sql.Tx) error {
		if err := authorizeAccountMutationTx(tx, actor, x.user, true); err != nil {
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
func authorizeAccountMutationTx(tx *sql.Tx, actor uuid.UUID, target User, allowModerator bool) error {
	role, active, mask, err := team.ResolveAdminPermissionState(context.Background(), tx, actor)
	if err != nil {
		if err == sql.ErrNoRows {
			return ErrForbidden
		}
		return err
	}
	if !active || actor == target.ID || target.IsSiteOwner {
		return ErrForbidden
	}
	if role == "admin" {
		return nil
	}
	if !allowModerator || role != "moderator" || target.Role != "user" {
		return ErrForbidden
	}
	if mask&team.PermAdminUsersManage == 0 {
		return ErrForbidden
	}
	return nil
}

const (
	maxUserTagCount = 10
	maxUserTagRunes = 32
)

func cloneTags(tags []string) []string {
	if len(tags) == 0 {
		return []string{}
	}
	out := make([]string, len(tags))
	copy(out, tags)
	return out
}

func normalizeUserTags(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		tag := strings.TrimSpace(entry)
		if tag == "" || utf8.RuneCountInString(tag) > maxUserTagRunes {
			return nil, ErrInvalidProfile
		}
		for _, r := range tag {
			if r < 0x20 || r == 0x7f {
				return nil, ErrInvalidProfile
			}
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
		if len(out) > maxUserTagCount {
			return nil, ErrInvalidProfile
		}
	}
	return out, nil
}

// AdminSetTags replaces a user's site display tags. Platform administrators may
// update tags on any user including themselves and peer admins; every change
// appends an immutable revision row.
func (s *Service) AdminSetTags(ctx context.Context, actor, target uuid.UUID, rawTags []string, reason string) ([]string, error) {
	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason == "" || len(trimmedReason) > 2048 {
		return nil, ErrInvalidProfile
	}
	tags, err := normalizeUserTags(rawTags)
	if err != nil {
		return nil, err
	}
	if s.db == nil {
		if !s.IsAdmin(actor) {
			return nil, ErrForbidden
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		x := s.accountByIDLocked(target)
		if x == nil {
			return nil, ErrUnauthorized
		}
		x.user.Tags = cloneTags(tags)
		x.profile.Tags = cloneTags(tags)
		return cloneTags(tags), nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var actorRole string
	var actorActive bool
	err = tx.QueryRowContext(ctx, `SELECT role::text,is_active FROM auth.users WHERE id=$1`, actor).Scan(&actorRole, &actorActive)
	if err == sql.ErrNoRows {
		return nil, ErrForbidden
	}
	if err != nil {
		return nil, err
	}
	if !actorActive || actorRole != "admin" {
		return nil, ErrForbidden
	}
	var currentTagsRaw []byte
	err = tx.QueryRowContext(ctx, `SELECT to_json(tags) FROM auth.users WHERE id=$1 FOR UPDATE`, target).Scan(&currentTagsRaw)
	if err == sql.ErrNoRows {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	tagsJSON, err := json.Marshal(tags)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth.users SET tags=ARRAY(SELECT jsonb_array_elements_text($2::jsonb)) WHERE id=$1`, target, tagsJSON); err != nil {
		return nil, err
	}
	var nextRev int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision_no),0)+1 FROM auth.user_tag_revisions WHERE user_id=$1`, target).Scan(&nextRev); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth.user_tag_revisions(id,user_id,revision_no,tags,changed_by,reason,created_at) VALUES($1,$2,$3,ARRAY(SELECT jsonb_array_elements_text($4::jsonb)),$5,$6,$7)`, uuid.New(), target, nextRev, tagsJSON, actor, trimmedReason, time.Now().UTC()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return cloneTags(tags), nil
}
