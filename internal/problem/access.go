package problem

import (
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

type AccessSummary struct {
	Sitewide   bool        `json:"sitewide"`
	Teams      []uuid.UUID `json:"teams"`
	UserCount  int         `json:"userCount"`
	HasDenials bool        `json:"hasDenials"`
}

func (s *Service) matchesScope(actor uuid.UUID, p *storedProblem, f ListFilter) bool {
	if f.TeamID != nil {
		found := false
		for _, g := range p.grants {
			if g.Subject == SubjectTeam && g.SubjectID == *f.TeamID && g.Effect == EffectAllow && (g.ExpiresAt == nil || g.ExpiresAt.After(time.Now())) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	scope := f.Scope
	if scope == "" {
		scope = "public"
		if s.identities != nil && s.identities.IsAdmin(actor) || s.canManageAllProblems(actor) {
			scope = "all"
		}
	}
	switch scope {
	case "public":
		return s.accessSummaryLocked(p).Sitewide
	case "owned":
		return p.OwnerID == actor
	case "shared":
		if p.OwnerID == actor {
			return false
		}
		roles := s.membershipRoles(actor)
		for _, g := range p.grants {
			if g.Effect == EffectAllow && g.Subject != SubjectSitewide && grantApplies(g, actor, roles, time.Now()) {
				return true
			}
		}
		return false
	case "all":
		return true
	default:
		return false
	}
}

func validTeamRoles(roles []teamModel.Role) bool {
	seen := map[teamModel.Role]bool{}
	for _, role := range roles {
		if seen[role] {
			return false
		}
		seen[role] = true
		if role != teamModel.RoleMember && role != teamModel.RoleAdmin && role != teamModel.RoleSuperAdmin && role != teamModel.RoleOwner {
			return false
		}
	}
	return true
}

func (s *Service) membershipRoles(actor uuid.UUID) map[uuid.UUID]teamModel.Role {
	if directory, ok := s.identities.(interface {
		TeamRolesForUser(uuid.UUID) map[uuid.UUID]teamModel.Role
	}); ok {
		return directory.TeamRolesForUser(actor)
	}
	out := map[uuid.UUID]teamModel.Role{}
	if s.identities != nil {
		for _, id := range s.identities.TeamIDsForUser(actor) {
			out[id] = teamModel.RoleMember
		}
	}
	return out
}

func grantApplies(g Grant, actor uuid.UUID, roles map[uuid.UUID]teamModel.Role, now time.Time) bool {
	if g.ExpiresAt != nil && !g.ExpiresAt.After(now) {
		return false
	}
	if g.Subject == SubjectUser {
		return g.SubjectID == actor
	}
	if g.Subject == SubjectSitewide {
		return len(g.TeamRoles) == 0
	}
	if g.Subject != SubjectTeam {
		return false
	}
	role, member := roles[g.SubjectID]
	return member && (len(g.TeamRoles) == 0 || slices.Contains(g.TeamRoles, role))
}

func (s *Service) explicitDenialLocked(actor uuid.UUID, p *storedProblem, permission Permission) bool {
	if actor == p.OwnerID || s.identities != nil && s.identities.IsAdmin(actor) || s.canManageAllProblems(actor) {
		return false
	}
	roles, now := s.membershipRoles(actor), time.Now()
	for _, g := range p.grants {
		if g.Effect == EffectDeny && (g.Permission == PermissionView || g.Permission == permission) && grantApplies(g, actor, roles, now) {
			return true
		}
	}
	return false
}

func (s *Service) accessSummaryLocked(p *storedProblem) *AccessSummary {
	out := &AccessSummary{Teams: []uuid.UUID{}}
	teams, users := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for _, g := range p.grants {
		if g.ExpiresAt != nil && !g.ExpiresAt.After(time.Now()) {
			continue
		}
		if g.Effect == EffectDeny {
			out.HasDenials = true
			continue
		}
		if g.Subject == SubjectSitewide {
			out.Sitewide = true
		} else if g.Subject == SubjectTeam {
			teams[g.SubjectID] = true
		} else if g.Subject == SubjectUser && g.SubjectID != p.OwnerID {
			users[g.SubjectID] = true
		}
	}
	// A sitewide view denial excludes every regular user.
	for _, g := range p.grants {
		if g.Subject == SubjectSitewide && g.Effect == EffectDeny && g.Permission == PermissionView && (g.ExpiresAt == nil || g.ExpiresAt.After(time.Now())) {
			out.Sitewide = false
			teams, users = map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
		}
	}
	for id := range teams {
		out.Teams = append(out.Teams, id)
	}
	slices.SortFunc(out.Teams, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	out.UserCount = len(users)
	return out
}
