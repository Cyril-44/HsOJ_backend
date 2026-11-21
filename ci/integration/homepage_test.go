package integration

import (
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/content"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

func TestSQLSitePageReadsPersistedPublishedAdminPost(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("site-page-a", "site-page-r", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	admin, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "site page admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.SetRole(admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	domains := teamModel.NewService(accounts)
	if err := domains.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	open := func() *content.Service {
		s := content.NewService(domains, accounts)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := open()
	page, err := first.PublicSitePage("about-en")
	if err == content.ErrNotFound {
		if _, _, err = first.CreatePost(admin.ID, content.PostInput{Slug: "about-en", Title: "About", Body: "Persistent site page", Visibility: content.VisibilityPublic}); err != nil && err != content.ErrSlugExists {
			t.Fatal(err)
		}
		page, err = first.PublicSitePage("about-en")
	}
	if err != nil || page.Title == "" || page.Body == "" {
		t.Fatalf("site page unavailable: %+v %v", page, err)
	}
	second, err := open().PublicSitePage("about-en")
	if err != nil || second != page {
		t.Fatalf("site page differs across instances: first=%+v second=%+v err=%v", page, second, err)
	}
}
