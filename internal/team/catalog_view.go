package team

import (
	"context"
	"strconv"

	"github.com/google/uuid"
)

// CanViewCatalog checks a top-level catalog grant for the current account.
// Catalog visibility is site-scoped; team membership and team overrides do not
// participate. Database failures fail closed because this read is used only
// to decide whether to broaden a catalog listing.
func (s *Service) CanViewCatalog(actor uuid.UUID, permission Permission) bool {
	if permission != PermProblemViewAll && permission != PermContestViewAll {
		return false
	}
	if s.db == nil {
		if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
			return false
		}
		if s.identities.IsAdmin(actor) {
			return true
		}
		role, ok := s.identities.(interface{ Role(uuid.UUID) string })
		if !ok || role.Role(actor) != "moderator" {
			return false
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		override := effectiveSiteOverride(s.siteOverrides[actor], s.globalOverrides[actor])
		return override.Allow&permission != 0 && override.Deny&permission == 0
	}
	var allowed bool
	if err := s.db.QueryRowContext(context.Background(), `SELECT `+CatalogViewSQL("$1", permission), actor).Scan(&allowed); err != nil {
		return false
	}
	return allowed
}

// CatalogViewSQL returns a boolean expression for a caller's bound UUID
// expression (for example "$1" or "u.id"). It uses indexed account and
// per-user override lookups, so callers can project catalog visibility
// without scanning permission rows for each catalog result.
func CatalogViewSQL(actorSQL string, permission Permission) string {
	if permission != PermProblemViewAll && permission != PermContestViewAll || actorSQL == "" {
		return "FALSE"
	}
	bit := int64(permission)
	bitSQL := strconv.FormatInt(bit, 10)
	return `EXISTS (
 SELECT 1 FROM auth.users catalog_user
 LEFT JOIN auth.user_overrides catalog_site ON catalog_site.parent_id='site' AND catalog_site.id=catalog_user.id::text AND catalog_site.deleted_at IS NULL
 LEFT JOIN auth.user_overrides catalog_global ON catalog_global.parent_id='' AND catalog_global.id=catalog_user.id::text AND catalog_global.deleted_at IS NULL
 WHERE catalog_user.id=` + actorSQL + `
   AND catalog_user.is_active
   AND (
     catalog_user.role='admin'
     OR (
       catalog_user.role='moderator'
       AND
       (COALESCE((catalog_site.data->>'Deny')::bigint,0) & ` + bitSQL + ` = 0)
       AND (
         (COALESCE((catalog_site.data->>'Allow')::bigint,0) & ` + bitSQL + ` <> 0)
         OR (
           (COALESCE((catalog_site.data->>'Allow')::bigint,0) & ` + bitSQL + ` = 0)
           AND (COALESCE((catalog_global.data->>'Allow')::bigint,0) & ` + bitSQL + ` <> 0)
           AND (COALESCE((catalog_global.data->>'Deny')::bigint,0) & ` + bitSQL + ` = 0)
         )
       )
     )
   )
 )`
}
