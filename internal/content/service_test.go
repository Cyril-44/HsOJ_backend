package content

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

type fakeIdentities struct {
	users  map[uuid.UUID]string
	admins map[uuid.UUID]bool
}

func newIdentities() *fakeIdentities {
	return &fakeIdentities{users: map[uuid.UUID]string{}, admins: map[uuid.UUID]bool{}}
}

func (f *fakeIdentities) add(name string) uuid.UUID {
	id := uuid.New()
	f.users[id] = name
	return id
}

func (f *fakeIdentities) IsAdmin(id uuid.UUID) bool { return f.admins[id] }
func (f *fakeIdentities) IsActiveUser(id uuid.UUID) bool {
	_, ok := f.users[id]
	return ok
}
func (f *fakeIdentities) DisplayName(id uuid.UUID) string { return f.users[id] }

// newFixture wires a content service against a real domain evaluator so the
// permission tiers (global / team / personal) are exercised end to end.
func newFixture(t *testing.T) (*Service, *teamModel.Service, *fakeIdentities, teamModel.Team, uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	identities := newIdentities()
	owner, member, outsider := identities.add("owner"), identities.add("member"), identities.add("outsider")
	platformAdmin := identities.add("platform")
	identities.admins[platformAdmin] = true
	domains := teamModel.NewService(identities)
	team, err := domains.CreateTeam(owner, teamModel.TeamInput{Name: "Team", IsPublic: true, JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	// member joins the open team (baseline member bits: blog.create etc.).
	if _, err := domains.JoinByUUID(member, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	service := NewService(domains, identities)
	return service, domains, identities, team, owner, member, outsider
}

func TestBlogPermissionTiers(t *testing.T) {
	service, domains, identities, team, owner, member, outsider := newFixture(t)

	// Personal tier: any active user publishes a personal blog in the global
	// domain; visibility choices are public / team / private.
	personal, _, err := service.CreatePost(outsider, PostInput{
		Slug: "personal-blog", Title: "Personal", Body: "# hello", Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if personal.TeamID != uuid.Nil || personal.Visibility != VisibilityPublic {
		t.Fatalf("unexpected personal blog: %+v", personal)
	}
	// Everyone reads the public tier.
	if _, _, err := service.Post(member, "personal-blog"); err != nil {
		t.Fatalf("public blog must be readable: %v", err)
	}

	// Team tier: members publish inside the domain (default domain-visible).
	teamBlog, _, err := service.CreatePost(member, PostInput{
		TeamID: team.ID, Slug: "team-blog", Title: "Team", Body: "internal draft", Visibility: VisibilityTeam,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Post(outsider, "team-blog"); err == nil {
		t.Fatal("outsider must not read a domain-tier blog")
	}
	if _, _, err := service.Post(owner, "team-blog"); err != nil {
		t.Fatalf("domain member must read a domain-tier blog: %v", err)
	}
	// Non-members cannot publish into the team domain.
	if _, _, err := service.CreatePost(outsider, PostInput{
		TeamID: team.ID, Slug: "intruder", Title: "Nope", Body: "x", Visibility: VisibilityTeam,
	}); err == nil {
		t.Fatal("outsider must not create team blogs")
	}

	// Private tier: author only.
	if _, _, err := service.CreatePost(outsider, PostInput{
		Slug: "diary", Title: "Diary", Body: "private notes", Visibility: VisibilityPrivate,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Post(member, "diary"); err == nil {
		t.Fatal("private blog must stay author-only")
	}

	// Global deny overrides pierce the personal tier (banned blogger); only
	// platform/root admins may write site-wide overrides.
	banned := identities.add("banned")
	platform := uuid.Nil
	for id := range identities.admins {
		platform = id
	}
	if _, err := domains.BatchUpdatePermissions(platform, uuid.Nil, "site", []teamModel.BatchPermissionUpdate{
		{UserID: banned, Deny: []string{"blog.create"}},
	}, "spam wave"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.CreatePost(banned, PostInput{
		Slug: "banned-blog", Title: "Banned", Body: "x", Visibility: VisibilityPublic,
	}); err == nil {
		t.Fatal("globally denied user must not publish")
	}

	// Moderation tier: a team admin hides the team blog; outsiders get 404,
	// moderators still read it, and the state is reversible.
	admin := identities.add("team-admin")
	if err := domains.ChangeMemberRole(owner, team.ID, admin, teamModel.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ModeratePost(admin, "team-blog", ModerationHidden, "report"); err != nil {
		t.Fatal(err)
	}
	reader := identities.add("reader")
	if _, err := domains.JoinByUUID(reader, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Post(reader, "team-blog"); err == nil {
		t.Fatal("hidden blog must vanish for ordinary readers")
	}
	if _, _, err := service.Post(admin, "team-blog"); err != nil {
		t.Fatalf("moderator must still read hidden blog: %v", err)
	}
	if _, _, err := service.Post(reader, "team-blog"); err == nil {
		t.Fatal("hidden blog must vanish for members too (the author still sees it)")
	}
	if _, err := service.ModeratePost(admin, "team-blog", ModerationPublished, "resolved"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Post(owner, "team-blog"); err != nil {
		t.Fatalf("restored blog must be readable again: %v", err)
	}
	// Ordinary members cannot moderate.
	if _, err := service.ModeratePost(member, "team-blog", ModerationRemoved, "abuse"); err == nil {
		t.Fatal("member must not moderate")
	}
	_ = teamBlog
}

func TestBlogRevisionLifecycle(t *testing.T) {
	service, _, identities, _, _, _, outsider := newFixture(t)
	var admin uuid.UUID
	for id, yes := range identities.admins {
		if yes {
			admin = id
		}
	}
	created, revisions, err := service.CreatePost(outsider, PostInput{
		Slug: "revisions", Title: "V1", Body: "first body", Visibility: VisibilityPublic,
	})
	if err != nil || len(revisions) != 1 {
		t.Fatalf("create: %v %+v", err, revisions)
	}
	updated, revisions, err := service.UpdatePost(outsider, "revisions", PostUpdate{
		Title: ptr("V2"), Body: ptr("second body"), Reason: "typo fix",
	})
	if err != nil || len(revisions) != 2 || updated.Title != "V2" {
		t.Fatalf("update: %v %+v", err, revisions)
	}
	// Retract then restore: restore creates a new active revision, history
	// is never rewritten.
	if err := service.DeletePost(outsider, "revisions", "take down"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Post(outsider, "revisions"); err != nil {
		t.Fatalf("author still sees retracted post: %v", err)
	}
	if _, _, err := service.RestorePost(outsider, "revisions", "back again"); err == nil {
		t.Fatal("owner must not restore a retracted blog")
	}
	if _, _, err := service.RestorePostRevision(admin, "revisions", created.CurrentRevisionID, "rollback deleted"); err == nil {
		t.Fatal("historical restore must not revive a deleted blog")
	}
	restored, revisions, err := service.RestorePost(admin, "revisions", "back again")
	if err != nil || len(revisions) != 3 || restored.DeletedAt != nil {
		t.Fatalf("restore: %v %+v", err, revisions)
	}
	// Restore from revision 1 copies the old body into a new revision.
	final, revisions, err := service.RestorePostRevision(outsider, "revisions", created.CurrentRevisionID, "rollback")
	if err != nil || final.Body != "first body" || len(revisions) != 4 {
		t.Fatalf("revision restore: %v %+v", err, revisions)
	}
	if revisions[0].Body != "first body" || revisions[0].State != StateSuperseded {
		t.Fatalf("historical revision content must stay untouched: %+v", revisions[0])
	}
	// Others cannot edit or retract someone else's blog.
	stranger := identities.add("stranger")
	if _, _, err := service.UpdatePost(stranger, "revisions", PostUpdate{Title: ptr("hijack")}); err == nil {
		t.Fatal("non-author edit must fail")
	}
	if err := service.DeletePost(uuid.New(), "revisions", "nope"); err == nil {
		t.Fatal("stranger retract must fail")
	}
	// Retract requires a non-empty reason.
	if err := service.DeletePost(outsider, "revisions", "  "); err == nil {
		t.Fatal("blank reason must fail")
	}
}

func TestPostHistoryContainsContentOnlyAndRestoreKeepsCurrentVisibility(t *testing.T) {
	service, _, _, _, owner, _, _ := newFixture(t)
	post, revisions, err := service.CreatePost(owner, PostInput{Slug: "content-only", Title: "First", Body: "first body", Visibility: VisibilityPublic})
	if err != nil {
		t.Fatal(err)
	}
	private := VisibilityPrivate
	post, revisions, err = service.UpdatePost(owner, post.Slug, PostUpdate{Visibility: &private})
	if err != nil || len(revisions) != 1 || post.Visibility != VisibilityPrivate {
		t.Fatalf("visibility-only change must update current state without adding content history: post=%+v revisions=%d err=%v", post, len(revisions), err)
	}
	body := "second body"
	_, revisions, err = service.UpdatePost(owner, post.Slug, PostUpdate{Body: &body})
	if err != nil || len(revisions) != 2 {
		t.Fatalf("content update: revisions=%d err=%v", len(revisions), err)
	}
	post, revisions, err = service.RestorePostRevision(owner, post.Slug, revisions[0].ID, "restore text")
	if err != nil || post.Body != "first body" || post.Visibility != VisibilityPrivate || len(revisions) != 3 {
		t.Fatalf("content restore must preserve current visibility: post=%+v revisions=%d err=%v", post, len(revisions), err)
	}
	encoded, err := json.Marshal(revisions[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "visibility") {
		t.Fatalf("revision snapshot contains non-content visibility: %s", encoded)
	}
}

func TestBlogListSearchAndSort(t *testing.T) {
	service, _, _, team, _, member, _ := newFixture(t)
	author := member
	for _, blog := range []PostInput{
		{Slug: "go-tips", Title: "Go tips", Body: "goroutines explained", Visibility: VisibilityPublic},
		{Slug: "rust-notes", Title: "Rust notes", Body: "borrow checker", Visibility: VisibilityPublic},
		{TeamID: team.ID, Slug: "team-internal", Title: "Internal", Body: "secret roadmap", Visibility: VisibilityTeam},
	} {
		if _, _, err := service.CreatePost(author, blog); err != nil {
			t.Fatal(err)
		}
	}
	// Search hits markdown bodies case-insensitively.
	page, err := service.ListPosts(author, PostQuery{ListQuery: ListQuery{Q: "BORROW"}})
	if err != nil || len(page.Items.([]PostListItem)) != 1 || page.Items.([]PostListItem)[0].Slug != "rust-notes" {
		t.Fatalf("body search: %v %+v", err, page.Items)
	}
	// Domain filter + title sort ascending.
	page, err = service.ListPosts(author, PostQuery{
		ListQuery: ListQuery{Sort: "title", Order: "asc"},
		TeamID:    &team.ID,
	})
	items := page.Items.([]PostListItem)
	if err != nil || len(items) != 1 || items[0].Slug != "team-internal" {
		t.Fatalf("domain filter: %v %+v", err, items)
	}
	if items[0].Body != "" {
		t.Fatal("list payloads must not carry markdown bodies")
	}
	// Author filter narrows to one author's posts.
	page, err = service.ListPosts(author, PostQuery{ListQuery: ListQuery{AuthorID: author}})
	if err != nil || len(page.Items.([]PostListItem)) != 3 {
		t.Fatalf("author filter: %v %+v", err, page.Items)
	}
	// Pagination walks cursors without duplicating items.
	page, err = service.ListPosts(author, PostQuery{ListQuery: ListQuery{Sort: "title", Order: "asc", Limit: 2}})
	if err != nil || len(page.Items.([]PostListItem)) != 2 || page.NextCursor == "" {
		t.Fatalf("first page: %v %+v", err, page)
	}
	next, err := service.ListPosts(author, PostQuery{ListQuery: ListQuery{Sort: "title", Order: "asc", Limit: 2, Cursor: page.NextCursor}})
	if err != nil || len(next.Items.([]PostListItem)) != 1 || next.NextCursor != "" {
		t.Fatalf("second page: %v %+v", err, next)
	}
	if next.Items.([]PostListItem)[0].Slug == page.Items.([]PostListItem)[0].Slug {
		t.Fatal("cursor page must not repeat items")
	}
	// Invalid cursors and sort keys are rejected.
	if _, err := service.ListPosts(author, PostQuery{ListQuery: ListQuery{Cursor: "!!!not-base64!!!"}}); err == nil {
		t.Fatal("invalid cursor must fail")
	}
	if _, err := service.ListPosts(author, PostQuery{ListQuery: ListQuery{Sort: "random"}}); err == nil {
		t.Fatal("invalid sort key must fail")
	}
}

func TestSharedCommentComponentOnBlogs(t *testing.T) {
	service, domains, identities, team, owner, member, outsider := newFixture(t)
	if _, _, err := service.CreatePost(member, PostInput{
		Slug: "commented", Title: "Blog", Body: "discuss below", Visibility: VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	// Floors are assigned sequentially across authors; parentID marks a
	// reply-to-floor branch while keeping the flat sequence.
	first, err := service.CreateComment(owner, "commented", uuid.Nil, "great **markdown** post")
	if err != nil || first.Floor != 1 {
		t.Fatalf("first floor: %+v %v", first, err)
	}
	second, err := service.CreateComment(outsider, "commented", uuid.Nil, "agreed")
	if err != nil || second.Floor != 2 {
		t.Fatalf("second floor: %+v %v", second, err)
	}
	branch, err := service.CreateComment(member, "commented", first.ID, "replying to floor 1")
	if err != nil || branch.Floor != 3 || branch.ParentID != first.ID {
		t.Fatalf("branch floor: %+v %v", branch, err)
	}
	// Markdown search is case-insensitive; parent filter selects a branch.
	page, err := service.ListComments(member, "commented", ListQuery{Q: "MARKDOWN"})
	if err != nil || len(page.Items.([]ReplyView)) != 1 || page.Items.([]ReplyView)[0].Floor != 1 {
		t.Fatalf("comment search: %v %+v", err, page.Items)
	}
	page, err = service.ListComments(member, "commented", ListQuery{ParentID: &first.ID})
	if err != nil || len(page.Items.([]ReplyView)) != 1 || page.Items.([]ReplyView)[0].Floor != 3 {
		t.Fatalf("branch filter: %v %+v", err, page.Items)
	}
	// Sort by floor desc flips the order.
	page, err = service.ListComments(member, "commented", ListQuery{Sort: "floor", Order: "desc"})
	items := page.Items.([]ReplyView)
	if err != nil || len(items) != 3 || items[0].Floor != 3 || items[2].Floor != 1 {
		t.Fatalf("floor sort: %v %+v", err, items)
	}
	// Edits append immutable revisions; only the author may edit.
	edited, err := service.UpdateComment(owner, first.ID, "great post (edited)", "clarity")
	if err != nil || edited.RevisionNo != 2 {
		t.Fatalf("edit: %+v %v", edited, err)
	}
	if _, err := service.UpdateComment(member, first.ID, "hijack", ""); err == nil {
		t.Fatal("non-author edit must fail")
	}
	revisions, err := service.CommentRevisions(owner, first.ID)
	if err != nil || len(revisions) != 2 || revisions[0].Body != "great **markdown** post" {
		t.Fatalf("revisions: %v %+v", err, revisions)
	}
	// Any current viewer of the parent blog can read immutable comment history.
	if _, err := service.CommentRevisions(member, first.ID); err != nil {
		t.Fatalf("authorized blog viewer must read comment history: %v", err)
	}
	if _, err := service.CommentRevisions(outsider, first.ID); err != nil {
		t.Fatalf("public blog viewer must read comment history: %v", err)
	}
	maxInt := int(^uint(0) >> 1)
	if _, err := service.ReplyRevisionPage(owner, first.ID, false, maxInt, 100); err != ErrInvalidInput {
		t.Fatalf("overflowing reply history page should be invalid: %v", err)
	}
	if _, err := service.PostRevisionPage(member, "commented", maxInt, 100); err != ErrInvalidInput {
		t.Fatalf("overflowing post history page should be invalid: %v", err)
	}
	// Moderators retract any comment; authors retract their own.
	admin := identities.add("team-admin")
	if err := domains.ChangeMemberRole(owner, team.ID, admin, teamModel.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := service.DeleteComment(admin, second.ID, "off topic"); err == nil {
		t.Fatal("moderator of the *team* domain must not moderate a global blog comment")
	}
	platform := identities.add("platform")
	identities.admins[platform] = true
	if err := service.DeleteComment(platform, second.ID, "off topic"); err != nil {
		t.Fatalf("platform admin moderates the global domain: %v", err)
	}
	page, err = service.ListComments(member, "commented", ListQuery{})
	if err != nil || len(page.Items.([]ReplyView)) != 2 {
		t.Fatalf("retracted comment must vanish from lists: %v %+v", err, page.Items)
	}
	restored, err := service.RestoreComment(outsider, second.ID, "appeal accepted")
	if err != nil || restored.State != StateActive {
		t.Fatalf("restore: %+v %v", restored, err)
	}
	// Restore-from-history keeps markdown immutable history.
	history, _ := service.CommentRevisions(owner, first.ID)
	rolled, err := service.RestoreCommentRevision(owner, first.ID, history[0].ID, "rollback wording")
	if err != nil || rolled.Body != "great **markdown** post" || rolled.RevisionNo != 3 {
		t.Fatalf("revision restore: %+v %v", rolled, err)
	}
}

func TestPostSettingsAreAdminOnlyIndependentAndPinnedFirst(t *testing.T) {
	service, domains, identities, team, owner, member, _ := newFixture(t)
	admin := uuid.Nil
	for id := range identities.admins {
		admin = id
	}
	first, _, err := service.CreatePost(owner, PostInput{Slug: "ordinary", Title: "A", Body: "body", Visibility: VisibilityPublic})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := service.CreatePost(owner, PostInput{Slug: "featured", Title: "Z", Body: "body", Visibility: VisibilityPublic})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetPostSettings(owner, first.Slug, PostSettings{Pinned: boolPtr(true), Reason: "feature"}); err != ErrForbidden {
		t.Fatalf("owner must not pin: %v", err)
	}
	if _, _, err := service.CreatePost(member, PostInput{TeamID: team.ID, Slug: "team-post", Title: "Team", Body: "body", Visibility: VisibilityTeam}); err != nil {
		t.Fatal(err)
	}
	if !domains.Authorized(owner, team.ID, teamModel.PermBlogModerate) {
		t.Fatal("fixture actor must hold ordinary blog moderation permission")
	}
	if _, err := service.SetPostSettings(owner, "team-post", PostSettings{Pinned: boolPtr(true), Reason: "moderate"}); err != ErrForbidden {
		t.Fatalf("domain moderator must not change platform settings: %v", err)
	}
	if _, err := service.SetPostSettings(admin, second.Slug, PostSettings{Pinned: boolPtr(true), CommentsLocked: boolPtr(true), Reason: "feature and freeze"}); err != nil {
		t.Fatal(err)
	}
	page, err := service.ListPosts(owner, PostQuery{ListQuery: ListQuery{Sort: "title", Order: "asc", Limit: 1}})
	items := page.Items.([]PostListItem)
	if err != nil || len(items) != 1 || items[0].Slug != second.Slug || !items[0].IsPinned {
		t.Fatalf("pin must precede requested sort and paging: %+v %v", page, err)
	}
	if _, err := service.CreateComment(owner, second.Slug, uuid.Nil, "new top-level"); err != ErrCommentsLocked {
		t.Fatalf("locked top-level comment: %v", err)
	}
	// Existing comments remain readable while the lock prevents new replies.
	if _, err := service.SetPostSettings(admin, second.Slug, PostSettings{CommentsLocked: boolPtr(false), Reason: "unlock"}); err != nil {
		t.Fatal(err)
	}
	comment, err := service.CreateComment(owner, second.Slug, uuid.Nil, "existing root")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetPostSettings(admin, second.Slug, PostSettings{CommentsLocked: boolPtr(true), Reason: "freeze"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateComment(owner, second.Slug, comment.ID, "reply"); err != ErrCommentsLocked {
		t.Fatalf("locked reply: %v", err)
	}
	if got, err := service.Comment(owner, comment.ID); err != nil || got.ID != comment.ID {
		t.Fatalf("existing comment read: %+v %v", got, err)
	}
	if _, err := service.SetPostSettings(admin, second.Slug, PostSettings{Pinned: boolPtr(false), Reason: "unpin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetPostSettings(admin, second.Slug, PostSettings{Pinned: boolPtr(false), Reason: "no-op"}); err != nil {
		t.Fatal(err)
	}
	page, err = service.ListPosts(owner, PostQuery{ListQuery: ListQuery{Sort: "title", Order: "asc", Limit: 2, AuthorID: owner}})
	items = page.Items.([]PostListItem)
	if err != nil || len(items) != 2 || items[0].Slug != first.Slug || items[1].Slug != second.Slug {
		t.Fatalf("unpin restores requested order: %+v %v", items, err)
	}
	ops, err := service.PostOperations(admin, second.Slug)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, op := range ops {
		actions = append(actions, op.Action)
	}
	want := []string{ActionCreate}
	if len(actions) != len(want) {
		t.Fatalf("current settings must not enter restorable content operations; got %v", actions)
	}
	for i := range want {
		if actions[i] != want[i] {
			t.Fatalf("audit actions = %v, want %v", actions, want)
		}
	}
}

func boolPtr(v bool) *bool { return &v }

func TestDiscussionTiebaFlow(t *testing.T) {
	service, domains, identities, team, owner, member, outsider := newFixture(t)

	// OP opens a thread inside the team domain (tieba mode).
	thread, _, err := service.CreateDiscussion(member, DiscussionInput{
		TeamID: team.ID, Title: "Weekly contest", Body: "Post your solutions",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Outsiders cannot open threads in a team domain.
	if _, _, err := service.CreateDiscussion(outsider, DiscussionInput{
		TeamID: team.ID, Title: "Intrusion", Body: "hello",
	}); err == nil {
		t.Fatal("outsider must not open team threads")
	}
	// Global threads are personal-tier and default-allow.
	if _, _, err := service.CreateDiscussion(outsider, DiscussionInput{
		Title: "Global chat", Body: "anyone here",
	}); err != nil {
		t.Fatal(err)
	}

	// Floors: sequential, reply-to-floor supported, outsiders blocked from
	// team threads entirely (no read, no reply).
	floor1, err := service.CreateFloor(owner, thread.ID, uuid.Nil, "solution A here")
	if err != nil || floor1.Floor != 1 {
		t.Fatalf("floor1: %+v %v", floor1, err)
	}
	if _, err := service.CreateFloor(outsider, thread.ID, uuid.Nil, "spam"); err == nil {
		t.Fatal("outsider must not reply in a team thread")
	}
	floor2, err := service.CreateFloor(member, thread.ID, floor1.ID, "thanks!")
	if err != nil || floor2.Floor != 2 || floor2.ParentID != floor1.ID {
		t.Fatalf("floor2: %+v %v", floor2, err)
	}

	// Moderators lock the thread: no new floors, edits still allowed.
	admin := identities.add("team-admin")
	if err := domains.ChangeMemberRole(owner, team.ID, admin, teamModel.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetDiscussionLock(admin, thread.ID, true, "flame war"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateFloor(owner, thread.ID, uuid.Nil, "late reply"); err != ErrLocked {
		t.Fatalf("locked thread must reject floors: %v", err)
	}
	if _, err := service.UpdateFloor(member, floor2.ID, "thanks!! (edit)", "typos"); err != nil {
		t.Fatalf("author edits stay allowed under lock: %v", err)
	}

	// Pin floats a thread to the top regardless of sort key.
	if _, err := service.SetDiscussionPin(admin, thread.ID, true, "important"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.CreateDiscussion(owner, DiscussionInput{
		TeamID: team.ID, Title: "Newer thread", Body: "fresh",
	}); err != nil {
		t.Fatal(err)
	}
	page, err := service.ListDiscussions(owner, DiscussionQuery{
		ListQuery: ListQuery{Sort: "createdAt", Order: "desc"}, TeamID: &team.ID,
	})
	items := page.Items.([]DiscussionListItem)
	if err != nil || len(items) != 2 || items[0].ID != thread.ID || !items[0].IsPinned {
		t.Fatalf("pinned thread must float: %v %+v", err, items)
	}

	// OP revision lifecycle mirrors blogs.
	updated, revisions, err := service.UpdateDiscussion(member, thread.ID, DiscussionUpdate{Title: ptr("Weekly contest v2")})
	if err != nil || len(revisions) != 2 || updated.Title != "Weekly contest v2" {
		t.Fatalf("OP update: %v %+v", err, revisions)
	}
	if err := service.DeleteDiscussion(admin, thread.ID, "cleanup"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.RestoreDiscussion(member, thread.ID, "revived"); err == nil {
		t.Fatal("discussion author must not restore a deleted thread")
	}
	var platform uuid.UUID
	for id, yes := range identities.admins {
		if yes {
			platform = id
		}
	}
	restored, _, err := service.RestoreDiscussion(platform, thread.ID, "revived")
	if err != nil || restored.DeletedAt != nil {
		t.Fatalf("thread restore: %v %+v", err, restored)
	}

	// Floor search/sort reuses the shared comment contract.
	page, err = service.ListFloors(owner, thread.ID, ListQuery{Q: "solution"})
	if err != nil || len(page.Items.([]ReplyView)) != 1 || page.Items.([]ReplyView)[0].Floor != 1 {
		t.Fatalf("floor search: %v %+v", err, page.Items)
	}
	if thread2, _, _ := service.Discussion(owner, thread.ID); thread2.FloorCount != 2 {
		t.Fatalf("floor count: %+v", thread2)
	}
}

func TestModeratedDiscussionVisibility(t *testing.T) {
	service, domains, identities, team, owner, member, outsider := newFixture(t)
	thread, _, err := service.CreateDiscussion(member, DiscussionInput{TeamID: team.ID, Title: "T", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	admin := identities.add("team-admin")
	if err := domains.ChangeMemberRole(owner, team.ID, admin, teamModel.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ModerateDiscussion(admin, thread.ID, ModerationHidden, "spoilers"); err != nil {
		t.Fatal(err)
	}
	reader := identities.add("reader")
	if _, err := domains.JoinByUUID(reader, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Discussion(reader, thread.ID); err == nil {
		t.Fatal("hidden thread must vanish for ordinary members")
	}
	if _, _, err := service.Discussion(admin, thread.ID); err != nil {
		t.Fatalf("moderator must read the hidden thread: %v", err)
	}
	if _, _, err := service.Discussion(member, thread.ID); err != nil {
		t.Fatalf("author must read their hidden thread: %v", err)
	}
	// Moderation is not editing: moderators cannot rewrite the OP.
	if _, _, err := service.UpdateDiscussion(admin, thread.ID, DiscussionUpdate{Title: ptr("censored")}); err == nil {
		t.Fatal("moderator must not edit the OP body")
	}
	if _, err := service.ModerateDiscussion(member, thread.ID, ModerationPublished, "self"); err == nil {
		t.Fatal("member must not moderate")
	}
	_ = outsider
}

func ptr[T any](value T) *T { return &value }

func TestPostVotesAndReplyReactions(t *testing.T) {
	service, _, identities, _, owner, member, outsider := newFixture(t)
	post, _, err := service.CreatePost(owner, PostInput{
		Slug: "vote-post", Title: "Vote Post", Body: "body", Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if post.AuthorDisplayName == "" {
		t.Fatalf("CreatePost must hydrate authorDisplayName: %+v", post)
	}

	// Vote validation & toggle
	if _, err := service.SetPostVote(member, "vote-post", "invalid"); err != ErrInvalidInput {
		t.Fatalf("invalid vote expected ErrInvalidInput, got %v", err)
	}
	s1, err := service.SetPostVote(member, "vote-post", VoteLike)
	if err != nil || s1.LikeCount != 1 || s1.DislikeCount != 0 || s1.MyVote != VoteLike {
		t.Fatalf("member like: %+v (%v)", s1, err)
	}
	s2, err := service.SetPostVote(outsider, "vote-post", VoteLike)
	if err != nil || s2.LikeCount != 2 || s2.DislikeCount != 0 || s2.MyVote != VoteLike {
		t.Fatalf("outsider like: %+v (%v)", s2, err)
	}
	s1, err = service.SetPostVote(member, "vote-post", VoteDislike)
	if err != nil || s1.LikeCount != 1 || s1.DislikeCount != 1 || s1.MyVote != VoteDislike {
		t.Fatalf("member switch dislike: %+v (%v)", s1, err)
	}
	fetched, _, err := service.Post(outsider, "vote-post")
	if err != nil || fetched.LikeCount != 1 || fetched.DislikeCount != 1 || fetched.MyVote != VoteLike {
		t.Fatalf("Post view votes mismatch: %+v (%v)", fetched, err)
	}
	s1, err = service.SetPostVote(member, "vote-post", VoteNone)
	if err != nil || s1.LikeCount != 1 || s1.DislikeCount != 0 || s1.MyVote != "" {
		t.Fatalf("clear vote: %+v (%v)", s1, err)
	}

	// Private post hides voting from non-readers
	if _, _, err := service.CreatePost(owner, PostInput{
		Slug: "secret-post", Title: "Secret", Body: "body", Visibility: VisibilityPrivate,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetPostVote(outsider, "secret-post", VoteLike); err != ErrForbidden {
		t.Fatalf("unreadable post vote expected ErrForbidden, got %v", err)
	}

	// Comment reactions & sorting
	comment, err := service.CreateComment(member, "vote-post", uuid.Nil, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetCommentReaction(member, comment.ID, "not-an-emoji", true); err != ErrInvalidInput {
		t.Fatalf("disallowed emoji expected ErrInvalidInput, got %v", err)
	}
	if _, err := service.SetCommentReaction(member, comment.ID, "🎉", true); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetCommentReaction(member, comment.ID, "👍", true); err != nil {
		t.Fatal(err)
	}
	reactions, err := service.SetCommentReaction(outsider, comment.ID, "👍", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(reactions) != 2 || reactions[0].Emoji != "👍" || reactions[0].Count != 2 || !reactions[0].Reacted || reactions[1].Emoji != "🎉" || reactions[1].Count != 1 || reactions[1].Reacted {
		t.Fatalf("unexpected sorted reactions: %+v", reactions)
	}
	// Duplicate add is idempotent
	reactions, err = service.SetCommentReaction(outsider, comment.ID, "👍", true)
	if err != nil || reactions[0].Count != 2 {
		t.Fatalf("duplicate reaction must stay idempotent: %+v (%v)", reactions, err)
	}
	// Toggle off
	reactions, err = service.SetCommentReaction(outsider, comment.ID, "👍", false)
	if err != nil || reactions[0].Count != 1 || reactions[0].Reacted {
		t.Fatalf("toggle off reaction: %+v (%v)", reactions, err)
	}

	// Locked blog comments block reactions; discussion floor reactions work until locked
	platformAdmin := uuid.Nil
	for id, isAdmin := range identities.admins {
		if isAdmin {
			platformAdmin = id
		}
	}
	if _, err := service.SetPostSettings(platformAdmin, "vote-post", PostSettings{CommentsLocked: ptr(true), Reason: "lock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetCommentReaction(member, comment.ID, "👍", false); err != ErrCommentsLocked {
		t.Fatalf("locked comments must reject reaction: %v", err)
	}

	thread, _, err := service.CreateDiscussion(owner, DiscussionInput{Title: "Thread", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	floor, err := service.CreateFloor(member, thread.ID, uuid.Nil, "first floor")
	if err != nil {
		t.Fatal(err)
	}
	fReactions, err := service.SetFloorReaction(outsider, floor.ID, "🚀", true)
	if err != nil || len(fReactions) != 1 || fReactions[0].Emoji != "🚀" {
		t.Fatalf("floor reaction: %+v (%v)", fReactions, err)
	}

	// Extended Unicode emojis (ZWJ, skin tones > 32 bytes, flags, keycaps)
	for _, extended := range []string{"🦄", "🥑", "👍🏽", "🇨🇳", "🏴󠁧󠁢󠁥󠁮󠁧󠁿", "1️⃣", "#️⃣", "👨‍👩‍👧‍👦", "👩🏻‍❤️‍💋‍👨🏿", "🐦‍🔥", "©️"} {
		res, err := service.SetFloorReaction(outsider, floor.ID, extended, true)
		if err != nil {
			t.Fatalf("extended emoji %q must be accepted: %v", extended, err)
		}
		if len(res) == 0 {
			t.Fatalf("extended emoji %q missing in result", extended)
		}
	}
	for _, invalid := range []string{"", "a", "hello", "1", "中文", "😀😀", "😀 ", " ", "\u200d", "😀\u200d", "👩🏻‍❤️‍💋‍👨🏿👩🏻‍❤️‍💋‍👨🏿"} {
		if _, err := service.SetFloorReaction(outsider, floor.ID, invalid, true); err != ErrInvalidInput {
			t.Fatalf("invalid reaction %q expected ErrInvalidInput, got %v", invalid, err)
		}
	}
}

var _ = strings.ToLower
