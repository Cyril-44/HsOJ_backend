package content

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

type sqlDirectoryPermissions struct{ admin uuid.UUID }

func (sqlDirectoryPermissions) Authorized(uuid.UUID, uuid.UUID, teamModel.Permission) bool {
	return false
}
func (sqlDirectoryPermissions) AllowedByDefault(uuid.UUID, uuid.UUID, teamModel.Permission) bool {
	return true
}
func (p sqlDirectoryPermissions) IsPlatformAdmin(actor uuid.UUID) bool { return actor == p.admin }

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
	admin := uuid.New()
	service := NewService(sqlDirectoryPermissions{admin: admin}, sqlDirectoryNames{})
	if err := service.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	owner, other, reader := uuid.New(), uuid.New(), uuid.New()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	oldSlug, newSlug, privateSlug := "sql-old-"+ids[0].String()[:8], "sql-new-"+ids[1].String()[:8], "sql-private-"+ids[2].String()[:8]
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
	if _, err := db.DB.Exec(`DELETE FROM content.operations WHERE parent_id=ANY($1::text[])`, []string{ids[0].String(), ids[1].String(), ids[2].String(), ids[3].String()}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, table := range []string{"content.posts", "content.discussions"} {
			_, _ = db.DB.Exec(`DELETE FROM `+table+` WHERE id=ANY($1::text[])`, []string{ids[0].String(), ids[1].String(), ids[2].String(), ids[3].String()})
		}
		_, _ = db.DB.Exec(`DELETE FROM content.operations WHERE parent_id=ANY($1::text[])`, []string{ids[0].String(), ids[1].String(), ids[2].String(), ids[3].String()})
	}()
	posts := []Post{
		{ID: ids[0], AuthorID: owner, Slug: oldSlug, Title: "Old", Body: "search phrase", Visibility: VisibilityPublic, ModerationState: ModerationPublished, CreatedAt: base, UpdatedAt: base},
		{ID: ids[1], AuthorID: owner, Slug: newSlug, Title: "New", Body: "search phrase", Visibility: VisibilityPublic, ModerationState: ModerationPublished, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour)},
		{ID: ids[2], AuthorID: other, Slug: privateSlug, Title: "Private", Body: "search phrase", Visibility: VisibilityPrivate, ModerationState: ModerationPublished, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour)},
	}
	for i := range posts {
		insert("content.posts", posts[i].ID, posts[i])
	}
	if _, err := db.DB.Exec(`UPDATE content.posts SET data=data-'isPinned'-'commentsLocked' WHERE id=$1`, ids[0].String()); err != nil {
		t.Fatal(err)
	}
	from, before := base.Add(30*time.Minute), base.Add(2*time.Hour)
	page, err := service.ListPosts(reader, PostQuery{ListQuery: ListQuery{Q: "SEARCH", Limit: 1, AuthorID: owner}, CreatedFrom: &from, CreatedBefore: &before})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items.([]PostListItem)) != 1 || page.Items.([]PostListItem)[0].ID != ids[1] {
		t.Fatalf("date/search/ACL paging mismatch: %+v", page)
	}
	invalidVisibility := Visibility("domain")
	if _, err := service.ListPosts(reader, PostQuery{Visibility: &invalidVisibility}); err != ErrInvalidInput {
		t.Fatalf("SQL list must reject legacy visibility=domain: %v", err)
	}
	if _, err := service.SetPostSettings(reader, oldSlug, PostSettings{Pinned: boolPtr(true), Reason: "forbidden"}); err != ErrForbidden {
		t.Fatalf("non-admin settings write: %v", err)
	}
	var beforeOps, afterOps int
	if err := db.DB.QueryRow(`SELECT count(*) FROM content.operations WHERE parent_id=$1`, ids[0].String()).Scan(&beforeOps); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetPostSettings(admin, oldSlug, PostSettings{Pinned: boolPtr(false), CommentsLocked: boolPtr(false), Reason: "legacy no-op"}); err != nil {
		t.Fatal(err)
	}
	if err := db.DB.QueryRow(`SELECT count(*) FROM content.operations WHERE parent_id=$1`, ids[0].String()).Scan(&afterOps); err != nil {
		t.Fatal(err)
	}
	var legacyKeysRemain bool
	if err := db.DB.QueryRow(`SELECT NOT (data ? 'isPinned') AND NOT (data ? 'commentsLocked') FROM content.posts WHERE id=$1`, ids[0].String()).Scan(&legacyKeysRemain); err != nil {
		t.Fatal(err)
	}
	if beforeOps != afterOps || !legacyKeysRemain {
		t.Fatalf("legacy no-op must preserve row and audit log: counts %d/%d, legacy=%v", beforeOps, afterOps, legacyKeysRemain)
	}
	if _, err := service.SetPostSettings(admin, oldSlug, PostSettings{Pinned: boolPtr(true), CommentsLocked: boolPtr(true), Reason: "pin and lock"}); err != nil {
		t.Fatal(err)
	}
	settingsPage, err := service.ListPosts(reader, PostQuery{ListQuery: ListQuery{Q: "SEARCH", Limit: 1, AuthorID: owner}})
	if err != nil || len(settingsPage.Items.([]PostListItem)) != 1 || settingsPage.Items.([]PostListItem)[0].ID != ids[0] {
		t.Fatalf("persisted pin must sort before page: %+v %v", settingsPage, err)
	}
	lockedPost, err := service.PostCurrent(reader, oldSlug)
	if err != nil || !lockedPost.CommentsLocked || !lockedPost.IsPinned {
		t.Fatalf("persisted settings read: %+v %v", lockedPost, err)
	}
	if _, err := service.CreateComment(reader, oldSlug, uuid.Nil, "new comment"); err != ErrCommentsLocked {
		t.Fatalf("persisted lock blocks comment creation: %v", err)
	}

	discussions := []Discussion{
		{ID: ids[0], AuthorID: owner, Title: "Unpinned", Body: "needle", ModerationState: ModerationPublished, CreatedAt: base, UpdatedAt: base},
		{ID: ids[1], AuthorID: owner, Title: "Pinned", Body: "needle", IsPinned: true, ModerationState: ModerationPublished, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(time.Hour)},
	}
	for i := range discussions {
		insert("content.discussions", discussions[i].ID, discussions[i])
	}
	dpage, err := service.ListDiscussions(reader, DiscussionQuery{ListQuery: ListQuery{Q: "NEEDLE", Limit: 1, AuthorID: owner}, CreatedFrom: &from, CreatedBefore: &before})
	if err != nil {
		t.Fatal(err)
	}
	if dpage.Total != 1 || dpage.Items.([]DiscussionListItem)[0].ID != ids[1] {
		t.Fatalf("discussion date/pinned paging mismatch: %+v", dpage)
	}
}
