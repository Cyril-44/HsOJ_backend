package api

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/content"
	"hsoj/internal/platform/config"
	teamModel "hsoj/internal/team"
)

func TestSQLContentHistoryAndReplyReads(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "content-sql-a", JWTRefreshSecret: "content-sql-r"})
	closeFixture(t, s)
	owner, ownerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	viewer, viewerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	post, _, err := s.contentService.CreatePost(owner, content.PostInput{TeamID: uuid.Nil, Slug: "sql-history-" + uuid.NewString()[:8], Title: "SQL history", Body: "first blog body", Visibility: content.VisibilityPublic})
	if err != nil {
		t.Fatal(err)
	}
	newTitle := "SQL history edited"
	newBody := "current blog body"
	_, _, err = s.contentService.UpdatePost(owner, post.Slug, content.PostUpdate{Title: &newTitle, Body: &newBody, Reason: "title"})
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.contentService.PostCurrent(viewer, post.Slug)
	if err != nil || current.RevisionNo != 2 {
		t.Fatalf("current post: %+v %v", current, err)
	}
	response := doJSON(t, s, "GET", "/blogs/"+post.Slug, viewerToken, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"revisions":[]`) || strings.Contains(response.Body.String(), "first blog body") {
		t.Fatalf("current post payload: %d %s", response.Code, response.Body.String())
	}
	if _, err = s.contentService.PostRevisionPage(viewer, post.Slug, 1, 20); err != content.ErrForbidden {
		t.Fatalf("public blog viewer got body history: %v", err)
	}
	pg, err := s.contentService.PostRevisionPage(owner, post.Slug, 1, 1)
	if err != nil || pg.Total != 2 || pg.Page != 1 || pg.PageSize != 1 {
		t.Fatalf("post history page: %+v %v", pg, err)
	}
	if strings.Contains(mustContentSQLJSON(pg.Items), "first blog body") {
		t.Fatalf("history metadata returned body: %s", mustContentSQLJSON(pg.Items))
	}
	maxInt := int(^uint(0) >> 1)
	if _, err = s.contentService.PostRevisionPage(owner, post.Slug, maxInt, 100); err != content.ErrInvalidInput {
		t.Fatalf("overflowing SQL post page: %v", err)
	}
	old, err := s.contentService.PostRevisionNumber(owner, post.Slug, 1)
	if err != nil || old.Body != "first blog body" {
		t.Fatalf("post revision detail: %+v %v", old, err)
	}
	response = doJSON(t, s, "GET", "/blogs/"+post.Slug+"/revisions?page=1&pageSize=1", ownerToken, "")
	if response.Code != 200 || strings.Contains(response.Body.String(), "first blog body") || !strings.Contains(response.Body.String(), `"total":2`) {
		t.Fatalf("post history metadata route: %d %s", response.Code, response.Body.String())
	}
	root, err := s.contentService.CreateComment(owner, post.Slug, uuid.Nil, "root phrase")
	if err != nil {
		t.Fatal(err)
	}
	child, err := s.contentService.CreateComment(viewer, post.Slug, root.ID, "quoted 'phrase' descendant")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.contentService.UpdateComment(viewer, child.ID, "quoted 'phrase' revised", "edit")
	if err != nil {
		t.Fatal(err)
	}
	roots, err := s.contentService.ListComments(viewer, post.Slug, content.ListQuery{View: "tree", Page: 1, PageSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	rootItems := roots.Items.([]content.ReplyView)
	if roots.Total != 1 || len(rootItems) != 1 || rootItems[0].ID != root.ID || rootItems[0].ChildCount != 1 {
		t.Fatalf("tree roots / child count: %+v", roots)
	}
	children, err := s.contentService.ListComments(viewer, post.Slug, content.ListQuery{ParentID: &root.ID, Page: 1, PageSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	childItems := children.Items.([]content.ReplyView)
	if children.Total != 1 || len(childItems) != 1 || childItems[0].ID != child.ID || childItems[0].Parent == nil || childItems[0].Parent.ID != root.ID {
		t.Fatalf("off-page parent metadata: %+v", children)
	}
	search, err := s.contentService.ListComments(viewer, post.Slug, content.ListQuery{View: "tree", Q: "'phrase'", Page: 1, PageSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	if search.Total != 1 || len(search.Items.([]content.ReplyView)) != 1 {
		t.Fatalf("quoted descendant search: %+v", search)
	}
	hist, err := s.contentService.ReplyRevisionPage(viewer, child.ID, false, 1, 1)
	if err != nil || hist.Total != 2 {
		t.Fatalf("reply history page: %+v %v", hist, err)
	}
	if strings.Contains(mustContentSQLJSON(hist.Items), "quoted 'phrase'") {
		t.Fatalf("reply history metadata returned body: %s", mustContentSQLJSON(hist.Items))
	}
	if _, err = s.contentService.ReplyRevisionPage(viewer, child.ID, false, maxInt, 100); err != content.ErrInvalidInput {
		t.Fatalf("overflowing SQL reply page: %v", err)
	}
	response = doJSON(t, s, "GET", "/blogs/"+post.Slug+"/comments/"+child.ID.String()+"/revisions?page=1&pageSize=1", viewerToken, "")
	if response.Code != 200 || strings.Contains(response.Body.String(), "quoted 'phrase'") || !strings.Contains(response.Body.String(), `"total":2`) {
		t.Fatalf("reply history metadata route: %d %s", response.Code, response.Body.String())
	}
	response = doJSON(t, s, "GET", "/blogs/"+post.Slug+"/comments/"+child.ID.String()+"/revisions/1", viewerToken, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), "quoted 'phrase' descendant") {
		t.Fatalf("reply history detail route: %d %s", response.Code, response.Body.String())
	}
	response = doJSON(t, s, "GET", "/blogs/"+post.Slug+"/comments/"+child.ID.String(), viewerToken, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"parent"`) {
		t.Fatalf("reply detail route: %d %s", response.Code, response.Body.String())
	}
	otherPost, _, err := s.contentService.CreatePost(owner, content.PostInput{TeamID: uuid.Nil, Slug: "other-history-" + uuid.NewString()[:8], Title: "Other", Body: "other", Visibility: content.VisibilityPublic})
	if err != nil {
		t.Fatal(err)
	}
	wrongComment := "/blogs/" + otherPost.Slug + "/comments/" + child.ID.String()
	for _, tc := range []struct{ method, path, body string }{
		{"GET", wrongComment, ""},
		{"PATCH", wrongComment, `{"body":"cross-parent edit"}`},
		{"DELETE", wrongComment, `{"reason":"cross-parent delete"}`},
		{"GET", wrongComment + "/revisions", ""},
		{"GET", wrongComment + "/revisions/1", ""},
		{"GET", wrongComment + "/operations", ""},
		{"POST", wrongComment + "/restore", `{"reason":"cross-parent restore"}`},
		{"POST", wrongComment + "/revisions/not-a-revision-id/restore", `{"reason":"cross-parent revision restore"}`},
	} {
		if got := doJSON(t, s, tc.method, tc.path, viewerToken, tc.body); got.Code != 404 {
			t.Fatalf("cross-parent comment route %s %s: %d %s", tc.method, tc.path, got.Code, got.Body.String())
		}
	}
	rev, err := s.contentService.ReplyRevisionNumber(viewer, child.ID, false, 1)
	if err != nil || rev.Body != "quoted 'phrase' descendant" {
		t.Fatalf("reply detail: %+v %v", rev, err)
	}
	team, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{Name: "History visibility " + uuid.NewString(), JoinType: teamModel.JoinClosed})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.teamService.ChangeMemberRole(owner, team.ID, viewer, teamModel.RoleMember); err != nil {
		t.Fatal(err)
	}
	teamPost, _, err := s.contentService.CreatePost(owner, content.PostInput{TeamID: team.ID, Slug: "team-history-" + uuid.NewString()[:8], Title: "Team", Body: "team body", Visibility: content.VisibilityTeam})
	if err != nil {
		t.Fatal(err)
	}
	teamReply, err := s.contentService.CreateComment(owner, teamPost.Slug, uuid.Nil, "team reply")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.contentService.ReplyRevisionPage(viewer, teamReply.ID, false, 1, 20); err != nil {
		t.Fatalf("current team member history: %v", err)
	}
	oldTeamRevision, err := s.contentService.PostRevisionNumber(owner, teamPost.Slug, 1)
	if err != nil {
		t.Fatal(err)
	}
	privateVisibility := content.VisibilityPrivate
	_, teamRevisions, err := s.contentService.UpdatePost(owner, teamPost.Slug, content.PostUpdate{Visibility: &privateVisibility})
	if err != nil || len(teamRevisions) != 1 {
		t.Fatalf("visibility-only change added content history: revisions=%d err=%v", len(teamRevisions), err)
	}
	if _, err := s.contentService.PostRevisionPage(viewer, teamPost.Slug, 1, 20); err != content.ErrNotFound {
		t.Fatalf("current private visibility did not gate history: %v", err)
	}
	newTeamBody := "new team body"
	if _, _, err = s.contentService.UpdatePost(owner, teamPost.Slug, content.PostUpdate{Body: &newTeamBody}); err != nil {
		t.Fatal(err)
	}
	teamPost, teamRevisions, err = s.contentService.RestorePostRevision(owner, teamPost.Slug, oldTeamRevision.ID, "restore body")
	if err != nil || teamPost.Visibility != content.VisibilityPrivate || teamPost.Body != "team body" || len(teamRevisions) != 3 {
		t.Fatalf("content restore changed current visibility: post=%+v revisions=%d err=%v", teamPost, len(teamRevisions), err)
	}
	teamVisibility := content.VisibilityTeam
	if _, _, err = s.contentService.UpdatePost(owner, teamPost.Slug, content.PostUpdate{Visibility: &teamVisibility}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.contentService.ReplyRevisionPage(viewer, teamReply.ID, false, 1, 20); err != nil {
		t.Fatalf("team visibility did not restore member access: %v", err)
	}
	if err = s.teamService.RemoveMember(owner, team.ID, viewer, "membership ended", false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.contentService.ReplyRevisionPage(viewer, teamReply.ID, false, 1, 20); err != content.ErrForbidden {
		t.Fatalf("former member retained history: %v", err)
	}
	privatePost, _, err := s.contentService.CreatePost(owner, content.PostInput{TeamID: uuid.Nil, Slug: "private-history-" + uuid.NewString()[:8], Title: "Private", Body: "private", Visibility: content.VisibilityPrivate})
	if err != nil {
		t.Fatal(err)
	}
	privateReply, err := s.contentService.CreateComment(owner, privatePost.Slug, uuid.Nil, "private reply")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.contentService.ReplyRevisionPage(viewer, privateReply.ID, false, 1, 20); err != content.ErrForbidden {
		t.Fatalf("private parent leaked history: %v", err)
	}
	disc, _, err := s.contentService.CreateDiscussion(owner, content.DiscussionInput{TeamID: uuid.Nil, Title: "SQL thread", Body: "OP old body"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.contentService.UpdateDiscussion(owner, disc.ID, content.DiscussionUpdate{Body: ptrString("OP latest body")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.contentService.DiscussionCurrent(viewer, disc.ID)
	if err != nil {
		t.Fatalf("current discussion read: %v", err)
	}
	response = doJSON(t, s, "GET", "/discussions/"+disc.ID.String(), viewerToken, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"revisions":[]`) || strings.Contains(response.Body.String(), "OP old body") {
		t.Fatalf("current discussion payload: %d %s", response.Code, response.Body.String())
	}
	discPage, err := s.contentService.DiscussionRevisionPage(viewer, disc.ID, 1, 1)
	if err != nil || discPage.Total != 2 || strings.Contains(mustContentSQLJSON(discPage.Items), "OP old body") {
		t.Fatalf("discussion metadata: %+v %v", discPage, err)
	}
	discRev, err := s.contentService.DiscussionRevisionNumber(viewer, disc.ID, 1)
	if err != nil || discRev.Body != "OP old body" {
		t.Fatalf("discussion revision detail: %+v %v", discRev, err)
	}
	response = doJSON(t, s, "GET", "/discussions/"+disc.ID.String()+"/revisions?page=1&pageSize=1", viewerToken, "")
	if response.Code != 200 || strings.Contains(response.Body.String(), "OP old body") || !strings.Contains(response.Body.String(), `"total":2`) {
		t.Fatalf("discussion history metadata route: %d %s", response.Code, response.Body.String())
	}
	response = doJSON(t, s, "GET", "/discussions/"+disc.ID.String()+"/revisions/1", viewerToken, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), "OP old body") {
		t.Fatalf("discussion history detail route: %d %s", response.Code, response.Body.String())
	}
	floor, err := s.contentService.CreateFloor(owner, disc.ID, uuid.Nil, "SQL floor")
	if err != nil {
		t.Fatal(err)
	}
	otherDiscussion, _, err := s.contentService.CreateDiscussion(owner, content.DiscussionInput{TeamID: uuid.Nil, Title: "Other SQL thread", Body: "Other OP"})
	if err != nil {
		t.Fatal(err)
	}
	wrongFloor := "/discussions/" + otherDiscussion.ID.String() + "/replies/" + floor.ID.String()
	for _, tc := range []struct{ method, path, body string }{
		{"GET", wrongFloor, ""},
		{"PATCH", wrongFloor, `{"body":"cross-parent edit"}`},
		{"DELETE", wrongFloor, `{"reason":"cross-parent delete"}`},
		{"GET", wrongFloor + "/revisions", ""},
		{"GET", wrongFloor + "/revisions/1", ""},
		{"GET", wrongFloor + "/operations", ""},
		{"POST", wrongFloor + "/restore", `{"reason":"cross-parent restore"}`},
		{"POST", wrongFloor + "/revisions/not-a-revision-id/restore", `{"reason":"cross-parent revision restore"}`},
	} {
		if got := doJSON(t, s, tc.method, tc.path, viewerToken, tc.body); got.Code != 404 {
			t.Fatalf("cross-parent floor route %s %s: %d %s", tc.method, tc.path, got.Code, got.Body.String())
		}
	}
	if got := doJSON(t, s, "GET", "/discussions/"+disc.ID.String()+"/replies/"+floor.ID.String(), viewerToken, ""); got.Code != 200 {
		t.Fatalf("floor detail at correct parent: %d %s", got.Code, got.Body.String())
	}
}

func mustContentSQLJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
func ptrString(v string) *string      { return &v }
