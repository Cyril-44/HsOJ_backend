package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

type permissionRowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// HasAdminPermission resolves one capability from current account and site
// override facts. Both *sql.DB and *sql.Tx satisfy the query interface.
func HasAdminPermission(ctx context.Context, db permissionRowQueryer, actor uuid.UUID, code string) (bool, error) {
	_, _, mask, err := ResolveAdminPermissionState(ctx, db, actor)
	if err != nil {
		return false, err
	}
	bit, ok := permissionCodes[code]
	return ok && bit&adminPermissionMask != 0 && mask&bit != 0, nil
}

// ResolveAdminPermissionState reads current account state and site capability
// bits in one targeted query. Both *sql.DB and *sql.Tx satisfy the interface.
func ResolveAdminPermissionState(ctx context.Context, db permissionRowQueryer, actor uuid.UUID) (string, bool, Permission, error) {
	var active bool
	var role string
	var siteRaw, globalRaw []byte
	err := db.QueryRowContext(ctx, `SELECT u.is_active,u.role::text,
 COALESCE((SELECT data FROM auth.user_overrides WHERE parent_id='site' AND id=u.id::text AND deleted_at IS NULL),'{}'::jsonb),
 COALESCE((SELECT data FROM auth.user_overrides WHERE parent_id='' AND id=u.id::text AND deleted_at IS NULL),'{}'::jsonb)
 FROM auth.users u WHERE u.id=$1`, actor).Scan(&active, &role, &siteRaw, &globalRaw)
	if err != nil {
		return "", false, 0, err
	}
	mask, err := resolveAdminPermissionMask(active, role, siteRaw, globalRaw)
	if err != nil {
		return "", false, 0, err
	}
	return role, active, mask, nil
}

func resolveAdminPermissionMask(active bool, role string, siteRaw, globalRaw []byte) (Permission, error) {
	if !active {
		return 0, nil
	}
	if role == "admin" {
		return adminPermissionMask, nil
	}
	if role != "moderator" {
		return 0, nil
	}
	var site, global Override
	if err := json.Unmarshal(siteRaw, &site); err != nil {
		return 0, err
	}
	if err := json.Unmarshal(globalRaw, &global); err != nil {
		return 0, err
	}
	effective := effectiveSiteOverride(site, global)
	return effective.Allow & adminPermissionMask &^ effective.Deny, nil
}

// AdminPermissions resolves the current site capability set for one account.
// It reads only that account's role and site override rows; callers must not
// retain the result across requests.
func (s *Service) AdminPermissions(ctx context.Context, actor uuid.UUID) ([]string, error) {
	if s.db == nil {
		if !s.identities.IsActiveUser(actor) {
			return []string{}, nil
		}
		if s.identities.IsAdmin(actor) {
			return append([]string{}, AdminPermissionCodes...), nil
		}
		role, ok := s.identities.(interface{ Role(uuid.UUID) string })
		if !ok || role.Role(actor) != "moderator" {
			return []string{}, nil
		}
		override := s.SiteOverridesFor(actor)
		return adminCodesFromLists(override.AllowPermissions, override.DenyPermissions), nil
	}
	_, _, mask, err := ResolveAdminPermissionState(ctx, s.db, actor)
	if err != nil {
		return nil, err
	}
	return codesForMask(mask), nil
}

func adminCodesFromLists(allow, deny []string) []string {
	var allowed, denied Permission
	for _, code := range allow {
		allowed |= permissionCodes[code]
	}
	for _, code := range deny {
		denied |= permissionCodes[code]
	}
	return codesForMask(allowed & adminPermissionMask &^ denied)
}

type permissionQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// PermissionSettingsForUsers returns explicit local overrides and permissions
// allowed after those overrides are cleared. Only the requested IDs are read.
func (s *Service) PermissionSettingsForUsers(ctx context.Context, scope uuid.UUID, users []uuid.UUID) (map[uuid.UUID]OverrideView, map[uuid.UUID][]string, error) {
	if s.db == nil {
		return s.permissionSettingsInMemory(scope, users)
	}
	return s.permissionSettingsForUsers(ctx, s.db, scope, users)
}

// permissionSettingsForUsers accepts a transaction so list projections share
// the list's repeatable-read snapshot.
func (s *Service) permissionSettingsForUsers(ctx context.Context, db permissionQueryer, scope uuid.UUID, users []uuid.UUID) (map[uuid.UUID]OverrideView, map[uuid.UUID][]string, error) {
	explicit := make(map[uuid.UUID]OverrideView, len(users))
	defaults := make(map[uuid.UUID][]string, len(users))
	if len(users) == 0 {
		return explicit, defaults, nil
	}
	localParent := scope.String()
	if scope == uuid.Nil {
		localParent = "site"
	}
	args := []any{scope.String(), localParent}
	marks := make([]string, 0, len(users))
	for _, id := range users {
		args = append(args, id)
		marks = append(marks, fmt.Sprintf("$%d", len(args)))
	}
	localTable, globalTable := "team.user_overrides", "auth.user_overrides"
	if scope == uuid.Nil {
		localTable, globalTable = "auth.user_overrides", "auth.user_overrides"
	}
	query := `SELECT u.id,u.is_active,(u.role='admin'),m.data#>>'{}',
 EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=$1 AND b.id=u.id::text AND b.deleted_at IS NULL),
 COALESCE((SELECT o.data FROM ` + localTable + ` o WHERE o.parent_id=$2 AND o.id=u.id::text AND o.deleted_at IS NULL),'{}'::jsonb),
 COALESCE((SELECT o.data FROM ` + globalTable + ` o WHERE o.parent_id='' AND o.id=u.id::text AND o.deleted_at IS NULL),'{}'::jsonb)
 FROM auth.users u LEFT JOIN team.members m ON m.parent_id=$1 AND m.id=u.id::text AND m.deleted_at IS NULL
 WHERE u.id IN (` + strings.Join(marks, ",") + `)`
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var active, admin, banned bool
		var role sql.NullString
		var localRaw, globalRaw []byte
		if err := rows.Scan(&id, &active, &admin, &role, &banned, &localRaw, &globalRaw); err != nil {
			return nil, nil, err
		}
		var local, global Override
		if err := json.Unmarshal(localRaw, &local); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(globalRaw, &global); err != nil {
			return nil, nil, err
		}
		defaultOverride := global
		if scope == uuid.Nil {
			local = effectiveSiteOverride(local, global)
			defaultOverride = local
		}
		explicit[id] = OverrideView{UserID: id, AllowPermissions: codesForMask(local.Allow), DenyPermissions: codesForMask(local.Deny)}
		var mask Permission
		if active && !banned {
			for _, p := range permissionCodes {
				if scope != uuid.Nil && p&siteResourceManagerPermissionMask != 0 {
					continue
				}
				decision := resolveDefaultFacts(defaultOverride, Role(role.String), role.Valid, func() bool { return admin }, p)
				if decision.Reason == "no_matching_rule" && scope == uuid.Nil && personalDefaultPermission(p) {
					decision = allow("personal_default")
				}
				if decision.Allowed {
					mask |= p
				}
			}
		}
		defaults[id] = codesForMask(mask)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return explicit, defaults, nil
}

func (s *Service) permissionSettingsInMemory(scope uuid.UUID, users []uuid.UUID) (map[uuid.UUID]OverrideView, map[uuid.UUID][]string, error) {
	explicit := s.OverridesForUsers(scope, users)
	defaults := make(map[uuid.UUID][]string, len(users))
	for _, id := range users {
		mask := Permission(0)
		for _, p := range permissionCodes {
			if scope != uuid.Nil && p&siteResourceManagerPermissionMask != 0 {
				continue
			}
			if s.authorizeWithoutScopeOverride(id, scope, p).Allowed {
				mask |= p
			}
		}
		defaults[id] = codesForMask(mask)
	}
	return explicit, defaults, nil
}

func (s *Service) authorizeWithoutScopeOverride(actor, scope uuid.UUID, p Permission) Decision {
	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
		return deny("account_inactive")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if scope == uuid.Nil {
		decision := resolveDefaultFacts(effectiveSiteOverride(s.siteOverrides[actor], s.globalOverrides[actor]), "", false, func() bool { return s.identities.IsAdmin(actor) }, p)
		if decision.Reason == "no_matching_rule" && personalDefaultPermission(p) {
			return allow("personal_default")
		}
		return decision
	}
	if _, ok := s.teams[scope]; !ok {
		return deny("team_not_found")
	}
	if _, ok := s.blacklists[scope][actor]; ok {
		return deny("team_blacklisted")
	}
	decision := resolveDefaultFacts(s.globalOverrides[actor], s.members[scope][actor], s.hasMember(scope, actor), func() bool { return s.identities.IsAdmin(actor) }, p)
	return decision
}

func personalDefaultPermission(p Permission) bool {
	switch p {
	case PermProblemCreate, PermContestCreate, PermDiscussionView, PermDiscussionCreate, PermDiscussionReply, PermBlogCreate, PermBlogComment, PermSubmissionCreate:
		return true
	default:
		return false
	}
}
