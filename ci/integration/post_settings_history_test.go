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

func TestSQLPostSettingsRemainCurrentStateInReadOnlyHistory(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()

	accounts := auth.New("post-settings-a", "post-settings-r", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	admin, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "settings admin")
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
	posts := content.NewService(domains, accounts)
	if err := posts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	slug := "settings-" + uuid.NewString()
	post, _, err := posts.CreatePost(admin.ID, content.PostInput{
		Slug: slug, Title: "Settings history", Body: "public post", Visibility: content.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := posts.SetPostSettings(admin.ID, slug, content.PostSettings{
		Pinned: boolPtr(true), CommentsLocked: boolPtr(true), Reason: "pin and lock for history regression",
	}); err != nil {
		t.Fatal(err)
	}
	var operations int
	if err := db.DB.QueryRow(`SELECT count(*) FROM content.operations WHERE parent_id=$1 AND deleted_at IS NULL AND data->>'action' IN ('pin','lock')`, post.ID.String()).Scan(&operations); err != nil || operations != 0 {
		t.Fatalf("current-state flags unexpectedly created content revisions: %d, %v", operations, err)
	}
	var pinned, locked bool
	if err := db.DB.QueryRow(`SELECT (data->>'isPinned')::boolean,(data->>'commentsLocked')::boolean FROM content.posts WHERE id=$1 AND deleted_at IS NULL`, post.ID.String()).Scan(&pinned, &locked); err != nil {
		t.Fatal(err)
	}
	if !pinned || !locked {
		t.Fatalf("current-state flags changed without a resource restore: pinned=%v locked=%v", pinned, locked)
	}
}

func boolPtr(value bool) *bool { return &value }
