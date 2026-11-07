package content

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/store"
)

type sqlDirectoryPermissions struct{}

func (sqlDirectoryPermissions) Authorized(uuid.UUID, uuid.UUID, domain.Permission) bool { return false }
func (sqlDirectoryPermissions) AllowedByDefault(uuid.UUID, uuid.UUID, domain.Permission) bool {
	return true
}
func (sqlDirectoryPermissions) IsPlatformAdmin(uuid.UUID) bool { return false }

type sqlDirectoryNames struct{}

func (sqlDirectoryNames) DisplayName(uuid.UUID) string { return "directory test" }

func TestSQLDirectoriesFilterBeforePagingAndPreserveACLAndPinnedOrder(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with isolated LIVE_DATABASE_URL")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	service := NewService(sqlDirectoryPermissions{}, sqlDirectoryNames{})
	if err := service.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	owner, other, reader := uuid.New(), uuid.New(), uuid.New()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	insert := func(table string, id uuid.UUID, value any) {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB.Exec(`INSERT INTO `+table+`(parent_id,id,data,deleted_at) VALUES('', $1, $2::jsonb, NULL)`, id.String(), raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{"content.posts", "content.discussions"} {
		if _, err := db.DB.Exec(`DELETE FROM `+table+` WHERE id=ANY($1::text[])`, []string{ids[0].String(), ids[1].String(), ids[2].String(), ids[3].String()}); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		for _, table := range []string{"content.posts", "content.discussions"} {
			_, _ = db.DB.Exec(`DELETE FROM `+table+` WHERE id=ANY($1::text[])`, []string{ids[0].String(), ids[1].String(), ids[2].String(), ids[3].String()})
		}
	}()
	posts := []Post{
		{ID: ids[0], AuthorID: owner, Slug: "sql-old", Title: "Old", Body: "search phrase", Visibility: VisibilityPublic, ModerationState: ModerationPublished, CreatedAt: base, UpdatedAt: base},
		{ID: ids[1], AuthorID: owner, Slug: "sql-new", Title: "New", Body: "search phrase", Visibility: VisibilityPublic, ModerationState: ModerationPublished, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour)},
		{ID: ids[2], AuthorID: other, Slug: "sql-private", Title: "Private", Body: "search phrase", Visibility: VisibilityPrivate, ModerationState: ModerationPublished, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour)},
	}
	for i := range posts {
		insert("content.posts", posts[i].ID, posts[i])
	}
	from, before := base.Add(30*time.Minute), base.Add(2*time.Hour)
	page, err := service.ListPosts(reader, PostQuery{ListQuery: ListQuery{Q: "SEARCH", Limit: 1}, CreatedFrom: &from, CreatedBefore: &before})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items.([]PostListItem)) != 1 || page.Items.([]PostListItem)[0].ID != ids[1] {
		t.Fatalf("date/search/ACL paging mismatch: %+v", page)
	}

	discussions := []Discussion{
		{ID: ids[0], AuthorID: owner, Title: "Unpinned", Body: "needle", ModerationState: ModerationPublished, CreatedAt: base, UpdatedAt: base},
		{ID: ids[1], AuthorID: owner, Title: "Pinned", Body: "needle", IsPinned: true, ModerationState: ModerationPublished, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour)},
	}
	for i := range discussions {
		insert("content.discussions", discussions[i].ID, discussions[i])
	}
	dpage, err := service.ListDiscussions(reader, DiscussionQuery{ListQuery: ListQuery{Q: "NEEDLE", Limit: 1}, CreatedFrom: &from, CreatedBefore: &before})
	if err != nil {
		t.Fatal(err)
	}
	if dpage.Total != 1 || dpage.Items.([]DiscussionListItem)[0].ID != ids[1] {
		t.Fatalf("discussion date/pinned paging mismatch: %+v", dpage)
	}
}
