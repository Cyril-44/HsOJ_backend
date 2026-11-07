package api

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/content"
	"hsoj/internal/domain"
	"hsoj/internal/platform/config"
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
	post, _, err := s.contentService.CreatePost(owner, content.PostInput{DomainID: domain.GlobalDomainID, Slug: "sql-history-" + uuid.NewString()[:8], Title: "SQL history", Body: "first blog body", Visibility: content.VisibilityPublic})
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
	response := doJSON(t, s, "GET", "/posts/"+post.Slug, viewerToken, "")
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
	response = doJSON(t, s, "GET", "/posts/"+post.Slug+"/revisions?page=1&pageSize=1", ownerToken, "")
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
	response = doJSON(t, s, "GET", "/comments/"+child.ID.String()+"/revisions?page=1&pageSize=1", viewerToken, "")
	if response.Code != 200 || strings.Contains(response.Body.String(), "quoted 'phrase'") || !strings.Contains(response.Body.String(), `"total":2`) {
		t.Fatalf("reply history metadata route: %d %s", response.Code, response.Body.String())
	}
	response = doJSON(t, s, "GET", "/comments/"+child.ID.String()+"/revisions/1", viewerToken, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), "quoted 'phrase' descendant") {
		t.Fatalf("reply history detail route: %d %s", response.Code, response.Body.String())
	}
	response = doJSON(t, s, "GET", "/comments/"+child.ID.String(), viewerToken, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"parent"`) {
		t.Fatalf("reply detail route: %d %s", response.Code, response.Body.String())
	}
	rev, err := s.contentService.ReplyRevisionNumber(viewer, child.ID, false, 1)
	if err != nil || rev.Body != "quoted 'phrase' descendant" {
		t.Fatalf("reply detail: %+v %v", rev, err)
	}
	team, err := s.domainService.CreateTeam(owner, domain.TeamInput{Name: "History visibility " + uuid.NewString(), JoinType: domain.JoinClosed})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.domainService.ChangeMemberRole(owner, team.ID, viewer, domain.RoleMember); err != nil {
		t.Fatal(err)
	}
	teamPost, _, err := s.contentService.CreatePost(owner, content.PostInput{DomainID: team.ID, Slug: "team-history-" + uuid.NewString()[:8], Title: "Team", Body: "team body", Visibility: content.VisibilityDomain})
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
	if err = s.domainService.RemoveMember(owner, team.ID, viewer, "membership ended", false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.contentService.ReplyRevisionPage(viewer, teamReply.ID, false, 1, 20); err != content.ErrForbidden {
		t.Fatalf("former member retained history: %v", err)
	}
	privatePost, _, err := s.contentService.CreatePost(owner, content.PostInput{DomainID: domain.GlobalDomainID, Slug: "private-history-" + uuid.NewString()[:8], Title: "Private", Body: "private", Visibility: content.VisibilityPrivate})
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
	disc, _, err := s.contentService.CreateDiscussion(owner, content.DiscussionInput{DomainID: domain.GlobalDomainID, Title: "SQL thread", Body: "OP old body"})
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
}

func mustContentSQLJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
func ptrString(v string) *string      { return &v }
