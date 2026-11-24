package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"

	"github.com/google/uuid"
)

type MemberRow struct {
	UserID             uuid.UUID `json:"userId"`
	Role               Role      `json:"role"`
	DisplayName        string    `json:"displayName"`
	Tags               []string  `json:"tags"`
	IsActive           bool      `json:"isActive"`
	AllowPermissions   []string  `json:"allowPermissions"`
	DenyPermissions    []string  `json:"denyPermissions"`
	DefaultPermissions *[]string `json:"defaultPermissions,omitempty"`
}
type MemberPage struct {
	Items    []MemberRow `json:"items"`
	Total    int         `json:"total"`
	Page     int         `json:"page"`
	PageSize int         `json:"pageSize"`
}

// ListMembersPage authorizes, counts and projects just one server page. It
// never loads team contests, other members' profiles or account email addresses.
func (s *Service) ListMembersPage(ctx context.Context, actor, team uuid.UUID, query string, role Role, page, size int) (MemberPage, error) {
	result := MemberPage{Items: []MemberRow{}, Page: page, PageSize: size}
	query = strings.TrimSpace(query)
	if len(query) > 128 || page < 1 || page > 1000000 || size < 1 || size > 100 || role != "" && role != RoleMember && role != RoleAdmin && role != RoleSuperAdmin && role != RoleOwner {
		return result, ErrInvalidInput
	}
	if s.db == nil {
		if !s.IsMember(team, actor) && !s.identities.IsAdmin(actor) {
			return result, ErrForbidden
		}
		members := s.Members(team)
		ids := make([]uuid.UUID, 0, len(members))
		for id := range members {
			ids = append(ids, id)
		}
		overrides := s.OverridesForUsers(team, ids)
		tagProvider, _ := s.identities.(interface{ UserTags(uuid.UUID) []string })
		for id, memberRole := range members {
			name := s.identities.DisplayName(id)
			if role != "" && role != memberRole || !strings.Contains(strings.ToLower(name+" "+id.String()), strings.ToLower(query)) {
				continue
			}
			o := overrides[id]
			tags := []string{}
			if tagProvider != nil {
				tags = tagProvider.UserTags(id)
			}
			result.Items = append(result.Items, MemberRow{UserID: id, Role: memberRole, DisplayName: name, Tags: tags, IsActive: s.identities.IsActiveUser(id), AllowPermissions: o.AllowPermissions, DenyPermissions: o.DenyPermissions})
		}
		sort.Slice(result.Items, func(i, j int) bool {
			a, b := result.Items[i], result.Items[j]
			if a.DisplayName == b.DisplayName {
				return a.UserID.String() < b.UserID.String()
			}
			return a.DisplayName < b.DisplayName
		})
		result.Total = len(result.Items)
		start := min((page-1)*size, len(result.Items))
		result.Items = result.Items[start:min(start+size, len(result.Items))]
		if s.identities.IsActiveUser(actor) && (s.identities.IsAdmin(actor) || s.IsTeamAdmin(team, actor)) {
			ids := make([]uuid.UUID, 0, len(result.Items))
			for _, item := range result.Items {
				ids = append(ids, item.UserID)
			}
			_, effective, err := s.PermissionSettingsForUsers(ctx, team, ids)
			if err != nil {
				return result, err
			}
			for i := range result.Items {
				permissions := effective[result.Items[i].UserID]
				result.Items[i].DefaultPermissions = &permissions
			}
		}
		return result, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	var exists, allowed, canManage bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM team.teams WHERE parent_id='' AND id=$1 AND deleted_at IS NULL),
 EXISTS(SELECT 1 FROM auth.users u WHERE u.id=$2 AND u.is_active AND (u.role='admin' OR EXISTS(
 SELECT 1 FROM team.members m WHERE m.parent_id=$1 AND m.id=u.id::text AND m.deleted_at IS NULL AND NOT EXISTS(
 SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL)))),
 EXISTS(SELECT 1 FROM auth.users u WHERE u.id=$2 AND u.is_active AND (u.role='admin' OR EXISTS(
 SELECT 1 FROM team.members m WHERE m.parent_id=$1 AND m.id=u.id::text AND m.deleted_at IS NULL AND m.data#>>'{}' IN ('admin','super_admin','owner') AND NOT EXISTS(
 SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL))))`, team.String(), actor).Scan(&exists, &allowed, &canManage)
	if err != nil {
		return result, err
	}
	if !exists {
		return result, ErrNotFound
	}
	if !allowed {
		return result, ErrForbidden
	}
	const base = ` FROM team.members m JOIN auth.users u ON u.id=m.id::uuid
 WHERE m.parent_id=$1 AND m.deleted_at IS NULL
 AND ($2='' OR strpos(lower(u.display_name || ' ' || m.id),lower($2))>0)
 AND ($3='' OR m.data#>>'{}'=$3)`
	args := []any{team.String(), query, string(role)}
	if err = tx.QueryRowContext(ctx, `SELECT count(*)`+base, args...).Scan(&result.Total); err != nil {
		return result, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT u.id,m.data#>>'{}',u.display_name,to_json(u.tags),u.is_active,
 COALESCE((SELECT o.data FROM team.user_overrides o WHERE o.parent_id=m.parent_id AND o.id=m.id AND o.deleted_at IS NULL),'{}'::jsonb)`+base+` ORDER BY u.display_name,u.id LIMIT $4 OFFSET $5`, append(args, size, (page-1)*size)...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var item MemberRow
		var tagsRaw, raw []byte
		var overrides Override
		if err = rows.Scan(&item.UserID, &item.Role, &item.DisplayName, &tagsRaw, &item.IsActive, &raw); err != nil {
			return result, err
		}
		if len(tagsRaw) > 0 {
			if err = json.Unmarshal(tagsRaw, &item.Tags); err != nil {
				return result, err
			}
		}
		if item.Tags == nil {
			item.Tags = []string{}
		}
		if err = json.Unmarshal(raw, &overrides); err != nil {
			return result, err
		}
		item.AllowPermissions = codesForMask(overrides.Allow)
		item.DenyPermissions = codesForMask(overrides.Deny)
		result.Items = append(result.Items, item)
	}
	if err = rows.Err(); err != nil {
		return result, err
	}
	if err = rows.Close(); err != nil {
		return result, err
	}
	if canManage {
		ids := make([]uuid.UUID, 0, len(result.Items))
		for _, item := range result.Items {
			ids = append(ids, item.UserID)
		}
		_, effective, err := s.permissionSettingsForUsers(ctx, tx, team, ids)
		if err != nil {
			return result, err
		}
		for i := range result.Items {
			permissions := effective[result.Items[i].UserID]
			result.Items[i].DefaultPermissions = &permissions
		}
	}
	return result, tx.Commit()
}
