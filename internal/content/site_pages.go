package content

import (
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// SitePage contains only the current title and body used by the public site
// pages. It deliberately does not expose blog metadata or revision history.
type SitePage struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

var ErrInvalidSitePage = errors.New("invalid site page")

// PublicSitePage reads the one reserved root-domain blog slug permitted for a
// canonical site page. Arbitrary blog slugs are never accepted here.
func (s *Service) PublicSitePage(slug string) (SitePage, error) {
	if !validSitePageSlug(slug) {
		return SitePage{}, ErrInvalidSitePage
	}
	if s.db != nil {
		var title, body string
		err := s.db.QueryRow(`
			SELECT p.data->>'title', p.data->>'body'
			FROM content.posts AS p
			JOIN auth.users AS u ON u.id::text = p.data->>'authorId'
			WHERE p.data->>'slug' = $1
			  AND p.data->>'domainId' = '00000000-0000-0000-0000-000000000000'
			  AND p.data->>'visibility' = 'public'
			  AND p.data->>'moderationState' = 'published'
			  AND p.deleted_at IS NULL
		  AND COALESCE(p.data->>'deletedAt', '') = ''
		  AND u.is_active = true AND u.role = 'admin'
			LIMIT 1`, slug).Scan(&title, &body)
		if err == sql.ErrNoRows {
			return SitePage{}, ErrNotFound
		}
		if err != nil {
			return SitePage{}, err
		}
		return SitePage{Title: title, Body: body}, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.postBySlug[slug]
	if !ok {
		return SitePage{}, ErrNotFound
	}
	post := s.posts[id]
	if post == nil || post.DeletedAt != nil || post.DomainID != uuid.Nil || post.Visibility != VisibilityPublic || post.ModerationState != ModerationPublished || s.permissions == nil || !s.permissions.IsPlatformAdmin(post.AuthorID) {
		return SitePage{}, ErrNotFound
	}
	return SitePage{Title: post.Title, Body: post.Body}, nil
}

func validSitePageSlug(slug string) bool {
	switch slug {
	case "about-cn", "about-en", "terms-of-service-cn", "terms-of-service-en", "privacy-policy-cn", "privacy-policy-en", "disclaimer-cn", "disclaimer-en":
		return true
	default:
		return false
	}
}
