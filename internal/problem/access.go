package problem

import (
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
)

type AccessSummary struct {
	Sitewide   bool        `json:"sitewide"`
	Domains    []uuid.UUID `json:"domains"`
	UserCount  int         `json:"userCount"`
	HasDenials bool        `json:"hasDenials"`
}

func (s *Service) matchesScope(actor uuid.UUID, p *storedProblem, f ListFilter) bool {
	if f.DomainID != nil {
		found := false
		for _, g := range p.grants {
			if g.Subject == SubjectDomain && g.SubjectID == *f.DomainID && g.Effect == EffectAllow && (g.ExpiresAt == nil || g.ExpiresAt.After(time.Now())) {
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
		if s.identities != nil && s.identities.IsAdmin(actor) {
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
			if g.Effect == EffectAllow && !(g.Subject == SubjectDomain && g.SubjectID == uuid.Nil) && grantApplies(g, actor, roles, time.Now()) {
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

func validDomainRoles(roles []domain.Role) bool {
	seen := map[domain.Role]bool{}
	for _, role := range roles {
		if seen[role] {
			return false
		}
		seen[role] = true
		if role != domain.RoleMember && role != domain.RoleAdmin && role != domain.RoleSuperAdmin && role != domain.RoleOwner {
			return false
		}
	}
	return true
}

func (s *Service) membershipRoles(actor uuid.UUID) map[uuid.UUID]domain.Role {
	if directory, ok := s.identities.(interface {
		DomainRolesForUser(uuid.UUID) map[uuid.UUID]domain.Role
	}); ok {
		return directory.DomainRolesForUser(actor)
	}
	out := map[uuid.UUID]domain.Role{}
	if s.identities != nil {
		for _, id := range s.identities.TeamIDsForUser(actor) {
			out[id] = domain.RoleMember
		}
	}
	return out
}

func grantApplies(g Grant, actor uuid.UUID, roles map[uuid.UUID]domain.Role, now time.Time) bool {
	if g.ExpiresAt != nil && !g.ExpiresAt.After(now) {
		return false
	}
	if g.Subject == SubjectUser {
		return g.SubjectID == actor
	}
	if g.Subject != SubjectDomain {
		return false
	}
	if g.SubjectID == domain.GlobalDomainID {
		return len(g.DomainRoles) == 0
	}
	role, member := roles[g.SubjectID]
	return member && (len(g.DomainRoles) == 0 || slices.Contains(g.DomainRoles, role))
}

func (s *Service) explicitDenialLocked(actor uuid.UUID, p *storedProblem, permission Permission) bool {
	if actor == p.OwnerID || s.identities != nil && s.identities.IsAdmin(actor) {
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
	out := &AccessSummary{Domains: []uuid.UUID{}}
	domains, users := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for _, g := range p.grants {
		if g.ExpiresAt != nil && !g.ExpiresAt.After(time.Now()) {
			continue
		}
		if g.Effect == EffectDeny {
			out.HasDenials = true
			continue
		}
		if g.Subject == SubjectDomain {
			if g.SubjectID == domain.GlobalDomainID {
				out.Sitewide = true
			} else {
				domains[g.SubjectID] = true
			}
		} else if g.Subject == SubjectUser && g.SubjectID != p.OwnerID {
			users[g.SubjectID] = true
		}
	}
	// A root-domain view denial excludes every regular user.
	for _, g := range p.grants {
		if g.Subject == SubjectDomain && g.SubjectID == domain.GlobalDomainID && g.Effect == EffectDeny && g.Permission == PermissionView && (g.ExpiresAt == nil || g.ExpiresAt.After(time.Now())) {
			out.Sitewide = false
			domains, users = map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
		}
	}
	for id := range domains {
		out.Domains = append(out.Domains, id)
	}
	slices.SortFunc(out.Domains, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	out.UserCount = len(users)
	return out
}
