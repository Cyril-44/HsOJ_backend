package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/content"
	"hsoj/internal/domain"
	"hsoj/internal/platform/config"
)

func contentTestServer(t *testing.T) *Server {
	t.Helper()
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	sinkBootstrapAdmin(t, s)
	return s
}

func registerContentUser(t *testing.T, s *Server, email string) (uuid.UUID, string) {
	t.Helper()
	user, token, err := s.auth.Register(email, "password1234", "User "+email)
	if err != nil {
		t.Fatal(err)
	}
	return user.ID, token
}

func doJSON(t *testing.T, s *Server, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, path, reader)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	record := httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	return record
}

func TestBlogHTTPFlow(t *testing.T) {
	s := contentTestServer(t)
	authorID, authorToken := registerContentUser(t, s, "blogger@example.com")
	readerID, readerToken := registerContentUser(t, s, "reader@example.com")

	// Create a personal public blog in the global domain (personal tier).
	record := doJSON(t, s, http.MethodPost, "/posts", authorToken,
		`{"slug":"markdown-tour","title":"Markdown tour","body":"# Heading\n\nSome **bold** text","visibility":"public"}`)
	if record.Code != http.StatusCreated || !strings.Contains(record.Body.String(), `"revisionNo":1`) {
		t.Fatalf("create blog: %d %s", record.Code, record.Body.String())
	}

	// Editing appends an immutable revision.
	record = doJSON(t, s, http.MethodPatch, "/posts/markdown-tour", authorToken,
		`{"title":"Markdown tour v2","reason":"clarity"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"revisionNo":2`) {
		t.Fatalf("edit blog: %d %s", record.Code, record.Body.String())
	}

	// Readers see the public tier; markdown search matches bodies.
	record = doJSON(t, s, http.MethodGet, "/posts?q=bold&sort=createdAt&order=asc", readerToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "markdown-tour") {
		t.Fatalf("search blogs: %d %s", record.Code, record.Body.String())
	}
	if strings.Contains(record.Body.String(), "Some **bold** text") {
		t.Fatal("list responses must not embed full markdown bodies")
	}
	record = doJSON(t, s, http.MethodGet, "/posts?q=nothing-matches", readerToken, "")
	if !strings.Contains(record.Body.String(), `"items":[]`) {
		t.Fatalf("empty search: %s", record.Body.String())
	}

	// Retract (privileged reason) hides the blog from readers, restore
	// brings it back, and revision restore rolls content forward.
	record = doJSON(t, s, http.MethodDelete, "/posts/markdown-tour", authorToken, `{"reason":"take down"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("retract blog: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/posts/markdown-tour", readerToken, "")
	if record.Code != http.StatusNotFound {
		t.Fatalf("retracted blog must 404 for readers: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/posts/markdown-tour", authorToken, "")
	if record.Code != http.StatusOK {
		t.Fatalf("author still sees retracted blog: %d %s", record.Code, record.Body.String())
	}
	var history struct {
		Data struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		} `json:"data"`
	}
	record = doJSON(t, s, http.MethodGet, "/posts/markdown-tour/revisions", authorToken, "")
	if err := json.Unmarshal(record.Body.Bytes(), &history); err != nil || len(history.Data.Items) != 2 {
		t.Fatalf("revisions: %s (%v)", record.Body.String(), err)
	}
	record = doJSON(t, s, http.MethodGet, "/posts/markdown-tour/revisions?page=9223372036854775807&pageSize=100", authorToken, "")
	if record.Code != http.StatusBadRequest {
		t.Fatalf("overflowing history page should be rejected: %d %s", record.Code, record.Body.String())
	}
	adminID, adminToken := registerContentUser(t, s, "site-admin@example.com")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	if record = doJSON(t, s, http.MethodPost, "/posts/markdown-tour/restore", authorToken, `{"reason":"owner bypass"}`); record.Code != http.StatusForbidden {
		t.Fatalf("blog owner restored deleted blog: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodPost, "/posts/markdown-tour/restore", adminToken, `{"reason":"admin restore"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"revisionNo":3`) {
		t.Fatalf("admin restore: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodPost, "/posts/markdown-tour/revisions/"+history.Data.Items[0].ID+"/restore",
		authorToken, `{"reason":"rollback wording"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"revisionNo":4`) {
		t.Fatalf("revision restore: %d %s", record.Code, record.Body.String())
	}

	// Moderation tier: a platform admin hides the blog; readers get 404,
	// the admin keeps access, and the state is reversible.
	record = doJSON(t, s, http.MethodPost, "/posts/markdown-tour/moderate", adminToken,
		`{"state":"hidden","reason":"reports"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"moderationState":"hidden"`) {
		t.Fatalf("moderate blog: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/posts/markdown-tour", readerToken, "")
	if record.Code != http.StatusNotFound {
		t.Fatalf("hidden blog must 404 for readers: %d", record.Code)
	}
	record = doJSON(t, s, http.MethodGet, "/posts/markdown-tour", adminToken, "")
	if record.Code != http.StatusOK {
		t.Fatalf("admin reads hidden blog: %d", record.Code)
	}
	// Ordinary readers cannot moderate.
	record = doJSON(t, s, http.MethodPost, "/posts/markdown-tour/moderate", readerToken,
		`{"state":"published","reason":"self"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("reader moderate: %d", record.Code)
	}
	_ = readerID
	_ = authorID
}

func TestBlogCommentsSearchAndSortHTTP(t *testing.T) {
	s := contentTestServer(t)
	_, authorToken := registerContentUser(t, s, "author@example.com")
	_, commenterToken := registerContentUser(t, s, "commenter@example.com")
	otherID, otherToken := registerContentUser(t, s, "other@example.com")

	if record := doJSON(t, s, http.MethodPost, "/posts", authorToken,
		`{"slug":"qiuzhi","title":"求知","body":"求推荐 Golang 书籍"}`); record.Code != http.StatusCreated {
		t.Fatalf("create blog: %d %s", record.Code, record.Body.String())
	}
	// Three floors across authors; floor 3 replies to floor 1.
	first := postComment(t, s, "/posts/qiuzhi/comments", commenterToken, `{"body":"《Go 语言圣经》值得一读"}`)
	if first.Data.Floor != 1 {
		t.Fatalf("first floor: %+v", first)
	}
	if second := postComment(t, s, "/posts/qiuzhi/comments", otherToken, `{"body":"同求，蹲一个后续"}`); second.Data.Floor != 2 {
		t.Fatalf("second floor: %+v", second)
	}
	third := postComment(t, s, "/posts/qiuzhi/comments", authorToken,
		`{"body":"谢谢推荐！","parentId":"`+first.Data.ID+`"}`)
	if third.Data.Floor != 3 || third.Data.ParentID != first.Data.ID {
		t.Fatalf("branch floor: %+v", third.Data)
	}

	// Markdown search, floor sorting and author filters.
	record := doJSON(t, s, http.MethodGet, "/posts/qiuzhi/comments?"+url.Values{"q": []string{"GO 语言"}}.Encode(), commenterToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"floor":1`) ||
		strings.Contains(record.Body.String(), `"floor":2`) {
		t.Fatalf("comment search: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/posts/qiuzhi/comments?sort=floor&order=desc", commenterToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"floor":3`) ||
		!strings.Contains(record.Body.String(), `"floor":1`) {
		t.Fatalf("floor sort: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/posts/qiuzhi/comments?authorId="+otherID.String(), commenterToken, "")
	if !strings.Contains(record.Body.String(), `"total":1`) || !strings.Contains(record.Body.String(), `"floor":2`) {
		t.Fatalf("author filter: %s", record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/posts/qiuzhi/comments?parentId="+first.Data.ID, commenterToken, "")
	if !strings.Contains(record.Body.String(), `"total":1`) || !strings.Contains(record.Body.String(), `"floor":3`) {
		t.Fatalf("branch filter: %s", record.Body.String())
	}

	// Edit -> revision 2; retract hides; restore returns.
	record = doJSON(t, s, http.MethodPatch, "/comments/"+first.Data.ID, commenterToken,
		`{"body":"《Go 语言圣经》(The Go Programming Language)","reason":"add title"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"revisionNo":2`) {
		t.Fatalf("edit comment: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodDelete, "/comments/"+first.Data.ID, commenterToken, `{"reason":"重发"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("retract comment: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/posts/qiuzhi/comments", commenterToken, "")
	if strings.Contains(record.Body.String(), `"floor":1"`) && strings.Contains(record.Body.String(), first.Data.ID) {
		t.Fatalf("retracted comment must vanish: %s", record.Body.String())
	}
	record = doJSON(t, s, http.MethodPost, "/comments/"+first.Data.ID+"/restore", commenterToken, `{"reason":"撤销删除"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"state":"active"`) {
		t.Fatalf("restore comment: %d %s", record.Code, record.Body.String())
	}
	// Revision history follows current parent-blog visibility.
	record = doJSON(t, s, http.MethodGet, "/comments/"+first.Data.ID+"/revisions", otherToken, "")
	if record.Code != http.StatusOK {
		t.Fatalf("authorized blog viewer revisions: %d", record.Code)
	}
	record = doJSON(t, s, http.MethodGet, "/comments/"+first.Data.ID+"/revisions", commenterToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"revisionNo":1`) || strings.Contains(record.Body.String(), `"body"`) {
		t.Fatalf("author revisions: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/comments/"+first.Data.ID+"/revisions/1", otherToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"revision":{"id"`) || !strings.Contains(record.Body.String(), `"body":`) {
		t.Fatalf("viewer revision detail: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/comments/"+first.Data.ID, otherToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"childCount":1`) {
		t.Fatalf("reply detail metadata: %d %s", record.Code, record.Body.String())
	}
}

type commentPayload struct {
	Data struct {
		ID       string `json:"id"`
		Floor    int    `json:"floor"`
		ParentID string `json:"parentId"`
		Body     string `json:"body"`
	} `json:"data"`
}

func postComment(t *testing.T, s *Server, path, token, body string) commentPayload {
	t.Helper()
	record := doJSON(t, s, http.MethodPost, path, token, body)
	if record.Code != http.StatusCreated {
		t.Fatalf("post comment %s: %d %s", path, record.Code, record.Body.String())
	}
	var payload commentPayload
	if err := json.Unmarshal(record.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestBlogSettingsHTTPAndLockedComments(t *testing.T) {
	s := contentTestServer(t)
	owner, ownerToken := registerContentUser(t, s, "settings-owner@example.com")
	reader, readerToken := registerContentUser(t, s, "settings-reader@example.com")
	admin, adminToken := registerContentUser(t, s, "settings-admin@example.com")
	if err := s.auth.SetRole(admin, "admin"); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodPost, "/posts", ownerToken,
		`{"slug":"settings-post","title":"Settings","body":"body","visibility":"public"}`); record.Code != http.StatusCreated {
		t.Fatalf("create post: %d %s", record.Code, record.Body.String())
	}
	if record := doJSON(t, s, http.MethodPatch, "/posts/settings-post/settings", readerToken,
		`{"pinned":true,"reason":"unauthorized"}`); record.Code != http.StatusForbidden {
		t.Fatalf("non-admin settings: %d %s", record.Code, record.Body.String())
	}
	root := postComment(t, s, "/posts/settings-post/comments", ownerToken, `{"body":"existing root"}`)
	if record := doJSON(t, s, http.MethodPatch, "/posts/settings-post/settings", adminToken,
		`{"pinned":true,"commentsLocked":true,"reason":"feature and freeze"}`); record.Code != http.StatusOK ||
		!strings.Contains(record.Body.String(), `"isPinned":true`) || !strings.Contains(record.Body.String(), `"commentsLocked":true`) || strings.Contains(record.Body.String(), `"body"`) {
		t.Fatalf("admin settings: %d %s", record.Code, record.Body.String())
	}
	if record := doJSON(t, s, http.MethodGet, "/comments/"+root.Data.ID, readerToken, ""); record.Code != http.StatusOK {
		t.Fatalf("existing comment remains readable: %d %s", record.Code, record.Body.String())
	}
	if record := doJSON(t, s, http.MethodPost, "/posts/settings-post/comments", readerToken,
		`{"body":"new comment"}`); record.Code != http.StatusConflict || !strings.Contains(record.Body.String(), "blog_comments_locked") {
		t.Fatalf("locked new comment: %d %s", record.Code, record.Body.String())
	}
	if record := doJSON(t, s, http.MethodPost, "/posts/settings-post/comments", readerToken,
		`{"parentId":"`+root.Data.ID+`","body":"new reply"}`); record.Code != http.StatusConflict || !strings.Contains(record.Body.String(), "blog_comments_locked") {
		t.Fatalf("locked new reply: %d %s", record.Code, record.Body.String())
	}
	if record := doJSON(t, s, http.MethodGet, "/posts", readerToken, ""); record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"slug":"settings-post"`) {
		t.Fatalf("settings blog remains visible: %d %s", record.Code, record.Body.String())
	}
	_ = owner
	_ = reader
}

func TestDiscussionTiebaHTTP(t *testing.T) {
	s := contentTestServer(t)
	ownerID, ownerToken := registerContentUser(t, s, "tieba-owner@example.com")
	opID, opToken := registerContentUser(t, s, "tieba-op@example.com")
	replierID, replierToken := registerContentUser(t, s, "tieba-replier@example.com")

	// Team domain; the OP joins (member baseline carries discussion.create
	// and discussion.reply).
	team, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "Tieba", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{opID, replierID} {
		if _, err := s.domainService.JoinByUUID(id, team.ID, "", ""); err != nil {
			t.Fatal(err)
		}
	}

	record := doJSON(t, s, http.MethodPost, "/discussions", opToken,
		`{"domainId":"`+team.ID.String()+`","title":"每周一题","body":"发题解，禁止灌水"}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("create thread: %d %s", record.Code, record.Body.String())
	}
	var created struct {
		Data struct {
			Discussion struct {
				ID string `json:"id"`
			} `json:"discussion"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	threadID := created.Data.Discussion.ID

	// Floors: sequential numbering, reply-to-floor branches.
	floor1 := postComment(t, s, "/discussions/"+threadID+"/posts", replierToken, `{"body":"第一题题解如下"}`)
	floor2 := postComment(t, s, "/discussions/"+threadID+"/posts", ownerToken,
		`{"body":"已收录","parentId":"`+floor1.Data.ID+`"}`)
	if floor1.Data.Floor != 1 || floor2.Data.Floor != 2 {
		t.Fatalf("floors: %+v %+v", floor1.Data, floor2.Data)
	}

	// Floor search hits markdown bodies.
	record = doJSON(t, s, http.MethodGet, "/discussions/"+threadID+"/posts?"+url.Values{"q": []string{"题解"}}.Encode(), opToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"floor":1`) {
		t.Fatalf("floor search: %d %s", record.Code, record.Body.String())
	}

	// A domain admin locks the thread: new floors are rejected with 409,
	// author edits still work.
	adminID, adminToken := registerContentUser(t, s, "tieba-admin@example.com")
	if err := s.domainService.ChangeMemberRole(ownerID, team.ID, adminID, domain.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	record = doJSON(t, s, http.MethodPost, "/discussions/"+threadID+"/lock", adminToken,
		`{"locked":true,"reason":"月末整理"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"isLocked":true`) {
		t.Fatalf("lock thread: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodPost, "/discussions/"+threadID+"/posts", replierToken, `{"body":"迟到"}`)
	if record.Code != http.StatusConflict || !strings.Contains(record.Body.String(), "discussion_locked") {
		t.Fatalf("locked floor: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodPatch, "/discussion-posts/"+floor1.Data.ID, replierToken,
		`{"body":"第一题题解（更新）","reason":"勘误"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("edit floor under lock: %d %s", record.Code, record.Body.String())
	}

	// Pin floats the thread to the top of the domain list.
	record = doJSON(t, s, http.MethodPost, "/discussions/"+threadID+"/pin", adminToken,
		`{"pinned":true,"reason":"置顶"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"isPinned":true`) {
		t.Fatalf("pin thread: %d %s", record.Code, record.Body.String())
	}
	if _, _, err := s.contentService.CreateDiscussion(opID, content.DiscussionInput{
		DomainID: team.ID, Title: "每周二题", Body: "second thread",
	}); err != nil {
		t.Fatal(err)
	}
	record = doJSON(t, s, http.MethodGet, "/discussions?domainId="+team.ID.String()+"&sort=createdAt&order=desc", opToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), threadID) {
		t.Fatalf("thread list: %d %s", record.Code, record.Body.String())
	}
	// Pinned thread sorts first.
	var listing struct {
		Data struct {
			Items []struct {
				ID       string `json:"id"`
				IsPinned bool   `json:"isPinned"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Data.Items) < 2 || listing.Data.Items[0].ID != threadID || !listing.Data.Items[0].IsPinned {
		t.Fatalf("pinned thread must lead the list: %s", record.Body.String())
	}

	// Moderation hides the thread from ordinary members.
	record = doJSON(t, s, http.MethodPost, "/discussions/"+threadID+"/moderate", adminToken,
		`{"state":"hidden","reason":"违规内容"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("moderate thread: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/discussions/"+threadID, replierToken, "")
	if record.Code != http.StatusNotFound {
		t.Fatalf("hidden thread must 404: %d", record.Code)
	}
	record = doJSON(t, s, http.MethodGet, "/discussions/"+threadID, opToken, "")
	if record.Code != http.StatusOK {
		t.Fatalf("author still reads hidden thread: %d", record.Code)
	}

	// Floor revision lifecycle mirrors blog comments.
	record = doJSON(t, s, http.MethodDelete, "/discussion-posts/"+floor2.Data.ID, ownerToken, `{"reason":"清理"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("delete floor: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodPost, "/discussion-posts/"+floor2.Data.ID+"/restore", ownerToken, `{"reason":"恢复"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("restore floor: %d %s", record.Code, record.Body.String())
	}
}

func TestContentRoutesFailClosedOnCaptcha(t *testing.T) {
	s := New(config.Config{
		AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour,
		JWTAccessSecret: "a", JWTRefreshSecret: "r",
		RecaptchaEnabled: true, RecaptchaV2SecretKey: "secret", RecaptchaV3SecretKey: "secret",
		RecaptchaVerifyURL: "http://127.0.0.1:1/unused",
	})
	_, token, err := s.auth.Register("content-captcha@example.com", "password1234", "Captcha")
	if err != nil {
		t.Fatal(err)
	}
	zero := uuid.Nil.String()
	endpoints := []struct {
		method, path, body string
	}{
		{http.MethodPost, "/posts", `{"slug":"x","title":"t","body":"b"}`},
		{http.MethodPost, "/posts/x/comments", `{"body":"hi"}`},
		{http.MethodPatch, "/comments/" + zero, `{"body":"hi"}`},
		{http.MethodPost, "/discussions", `{"title":"t","body":"b"}`},
		{http.MethodPatch, "/discussion-posts/" + zero, `{"body":"hi"}`},
	}
	for _, endpoint := range endpoints {
		record := doJSON(t, s, endpoint.method, endpoint.path, token, endpoint.body)
		if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "recaptcha_required") {
			t.Fatalf("%s %s captcha fail-closed: %d %s", endpoint.method, endpoint.path, record.Code, record.Body.String())
		}
	}
	// Business lists also fail closed without read verification.
	record := doJSON(t, s, http.MethodGet, "/posts?q=anything", token, "")
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "recaptcha_required") {
		t.Fatalf("/posts must require read verification: %d %s", record.Code, record.Body.String())
	}
}
