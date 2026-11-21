package content

import (
	"testing"
	"time"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

func TestPublicSitePageRequiresReservedPublicPublishedRootPostAndAdminAuthor(t *testing.T) {
	identities := newIdentities()
	admin := identities.add("admin")
	identities.admins[admin] = true
	ordinary := identities.add("ordinary")
	domains := teamModel.NewService(identities)
	service := NewService(domains, identities)
	base := Post{ID: uuid.New(), TeamID: uuid.Nil, AuthorID: admin, Slug: "about-en", Title: "Terms", Body: "Current text", Visibility: VisibilityPublic, ModerationState: ModerationPublished}
	service.posts[base.ID] = &storedPost{Post: base}
	service.postBySlug[base.Slug] = base.ID

	page, err := service.PublicSitePage("about-en")
	if err != nil || page != (SitePage{Title: "Terms", Body: "Current text"}) {
		t.Fatalf("PublicSitePage() = %#v, %v", page, err)
	}

	for _, slug := range []string{"ordinary-blog", "page-fr", "page-en", "PAGE-EN", " about-en"} {
		if _, err := service.PublicSitePage(slug); err != ErrInvalidSitePage {
			t.Errorf("slug %q error = %v, want ErrInvalidSitePage", slug, err)
		}
	}

	cases := []struct {
		name string
		edit func(*Post)
	}{
		{"ordinary author", func(p *Post) { p.AuthorID = ordinary }},
		{"non-root domain", func(p *Post) { p.TeamID = uuid.New() }},
		{"private", func(p *Post) { p.Visibility = VisibilityPrivate }},
		{"team visibility", func(p *Post) { p.Visibility = VisibilityTeam }},
		{"hidden", func(p *Post) { p.ModerationState = ModerationHidden }},
		{"removed", func(p *Post) { p.ModerationState = ModerationRemoved }},
		{"deleted", func(p *Post) { now := time.Now(); p.DeletedAt = &now }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := base
			tc.edit(&candidate)
			service.posts[base.ID] = &storedPost{Post: candidate}
			if _, err := service.PublicSitePage("about-en"); err != ErrNotFound {
				t.Fatalf("error = %v, want ErrNotFound", err)
			}
			service.posts[base.ID] = &storedPost{Post: base}
		})
	}
}
