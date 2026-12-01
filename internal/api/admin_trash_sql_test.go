package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/content"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	"hsoj/internal/social"
	teamModel "hsoj/internal/team"
)

func TestSQLUnifiedTrashLifecycle(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "trash-fixture-access", JWTRefreshSecret: "trash-fixture-refresh"})
	closeFixture(t, s)
	adminID, adminToken := fixUser(t, s, uuid.NewString()+"@example.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	moderatorID, moderatorToken := fixUser(t, s, uuid.NewString()+"@example.test")
	if err := s.auth.SetRole(moderatorID, "moderator"); err != nil {
		t.Fatal(err)
	}
	ownerID, ownerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	_, viewerToken := fixUser(t, s, uuid.NewString()+"@example.test")

	req := func(method, path, token string, body any, want int) json.RawMessage {
		t.Helper()
		raw := ""
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			raw = string(b)
		}
		record := doJSON(t, s, method, path, token, raw)
		if record.Code != want {
			t.Fatalf("%s %s: status %d want %d: %s", method, path, record.Code, want, record.Body.String())
		}
		var envelope struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(record.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Data
	}
	req(http.MethodPost, "/admin/users/permissions", adminToken, map[string]any{
		"reason":  "grant focused trash restore fixture capability",
		"updates": []any{map[string]any{"userId": moderatorID, "allow": []string{"admin.trash.manage"}}},
	}, http.StatusOK)
	listing := func(kind, q string, page, size int) struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	} {
		t.Helper()
		path := "/admin/trash?type=" + kind + "&page=" + strconv.Itoa(page) + "&pageSize=" + strconv.Itoa(size)
		if q != "" {
			path += "&q=" + url.QueryEscape(q)
		}
		var result struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
		}
		json.Unmarshal(req(http.MethodGet, path, adminToken, nil, 200), &result)
		return result
	}
	restoreAs := func(token, kind string, id uuid.UUID, reason string, expected int) {
		t.Helper()
		var body any = map[string]any{"reason": reason}
		if expected > 0 {
			body = map[string]any{"reason": reason, "expectedVersion": expected}
		}
		req(http.MethodPost, "/admin/trash/"+kind+"/"+id.String()+"/restore", token, body, 200)
	}
	restore := func(kind string, id uuid.UUID, reason string, expected int) {
		restoreAs(adminToken, kind, id, reason, expected)
	}
	req(http.MethodPost, "/admin/trash/contests/not-a-uuid/restore", adminToken, map[string]string{"reason": "bad id"}, 400)

	// A public paste becomes unavailable through both current and exact-version
	// routes on deletion, then returns as a new revision after admin restore.
	var paste social.Paste
	json.Unmarshal(req(http.MethodPost, "/pastes", ownerToken, social.PasteInput{Body: "public original", IsPublic: true}, 200), &paste)
	pastePath := "/pastes/" + paste.ID.String()
	var update social.Paste
	json.Unmarshal(req(http.MethodPatch, pastePath, ownerToken, social.PasteInput{ExpectedVersion: 1, Body: "public current", IsPublic: true}, 200), &update)
	if update.Version != 2 {
		t.Fatalf("paste update version=%d", update.Version)
	}
	req(http.MethodGet, pastePath, viewerToken, nil, 200)
	var sibling social.Paste
	json.Unmarshal(req(http.MethodPost, "/pastes", ownerToken, social.PasteInput{Body: "public current sibling", IsPublic: true}, 200), &sibling)
	req(http.MethodDelete, "/pastes/"+sibling.ID.String(), ownerToken, social.PasteInput{ExpectedVersion: 0, Reason: "stale"}, 400)
	req(http.MethodDelete, "/pastes/"+sibling.ID.String(), ownerToken, social.PasteInput{ExpectedVersion: 2, Reason: "stale"}, 409)
	req(http.MethodDelete, "/pastes/"+sibling.ID.String(), "", social.PasteInput{ExpectedVersion: 1, Reason: "anonymous"}, 401)
	req(http.MethodDelete, "/pastes/"+sibling.ID.String(), ownerToken, social.PasteInput{ExpectedVersion: 1, Reason: "sibling deleted"}, 200)
	var deletedPaste social.Paste
	json.Unmarshal(req(http.MethodDelete, pastePath, ownerToken, social.PasteInput{ExpectedVersion: 2, Reason: "owner removed clipboard"}, 200), &deletedPaste)
	if deletedPaste.DeletedAt == nil || deletedPaste.DeletedBy == nil || *deletedPaste.DeletedBy != ownerID {
		t.Fatalf("delete endpoint did not record actor/time: %+v", deletedPaste)
	}
	req(http.MethodGet, pastePath, "", nil, 401)
	req(http.MethodGet, pastePath, ownerToken, nil, 404)
	req(http.MethodGet, pastePath, viewerToken, nil, 404)
	req(http.MethodGet, pastePath+"/history/1", ownerToken, nil, 404)
	req(http.MethodGet, pastePath+"/history/2", ownerToken, nil, 404)
	var publicPage social.Page[social.Paste]
	json.Unmarshal(req(http.MethodGet, "/pastes?scope=public&q=current", viewerToken, nil, 200), &publicPage)
	if publicPage.Total != 0 || len(publicPage.Items) != 0 {
		t.Fatalf("deleted public pastes remain in public listing: %+v", publicPage)
	}
	page1, page2 := listing("pastes", "public current", 1, 1), listing("pastes", "public current", 2, 1)
	if page1.Total != 2 || page2.Total != 2 || len(page1.Items) != 1 || len(page2.Items) != 1 || page1.Items[0]["id"] == page2.Items[0]["id"] {
		t.Fatalf("paste trash paging: page1=%+v page2=%+v", page1, page2)
	}
	var pasteTrash map[string]any
	for _, entry := range append(page1.Items, page2.Items...) {
		if entry["id"] == paste.ID.String() {
			pasteTrash = entry
		}
	}
	if pasteTrash == nil || pasteTrash["deletedBy"] != ownerID.String() || pasteTrash["reason"] != "owner removed clipboard" || pasteTrash["version"] != float64(2) {
		t.Fatalf("paste trash entry missing deletion facts: %+v", pasteTrash)
	}
	req(http.MethodPost, "/admin/trash/pastes/"+paste.ID.String()+"/restore", ownerToken, map[string]any{"reason": "unauthorized", "expectedVersion": 2}, 403)
	restoreAs(moderatorToken, "pastes", paste.ID, "moderator restored clipboard", 2)
	restore("pastes", sibling.ID, "admin restored sibling clipboard", 1)
	remaining := listing("pastes", "public current", 1, 1)
	if remaining.Total != 0 {
		t.Fatalf("restored pastes remained in recycle bin: %+v", remaining)
	}
	var restoredPaste social.Paste
	json.Unmarshal(req(http.MethodGet, pastePath, ownerToken, nil, 200), &restoredPaste)
	if restoredPaste.Version != 3 || restoredPaste.Body != "public current" || !restoredPaste.IsPublic {
		t.Fatalf("paste restore did not append latest content: %+v", restoredPaste)
	}
	var pasteHistory social.Page[social.Paste]
	json.Unmarshal(req(http.MethodGet, pastePath+"/history", ownerToken, nil, 200), &pasteHistory)
	if pasteHistory.Total != 3 || pasteHistory.Items[2].Body != "public original" {
		t.Fatalf("paste history was rewritten: %+v", pasteHistory)
	}

	// Blogs and discussions use their native immutable content operation/history.
	post, _, err := s.contentService.CreatePost(ownerID, content.PostInput{Slug: "trash-sql-" + uuid.NewString()[:8], Title: "SQL trash blog", Body: "retained body", Visibility: content.VisibilityPublic})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.contentService.DeletePost(ownerID, post.Slug, "blog delete reason"); err != nil {
		t.Fatal(err)
	}
	blogs := listing("blogs", "SQL trash blog", 1, 1)
	if blogs.Total != 1 || blogs.Items[0]["id"] != post.ID.String() || blogs.Items[0]["deletedBy"] != ownerID.String() {
		t.Fatalf("blog trash listing: %+v", blogs)
	}
	req(http.MethodPost, "/blogs/"+post.Slug+"/restore", ownerToken, map[string]string{"reason": "owner bypass"}, 403)
	req(http.MethodPost, "/admin/trash/blogs/"+post.ID.String()+"/restore", ownerToken, map[string]string{"reason": "ordinary user bypass"}, 403)
	restoreAs(moderatorToken, "blogs", post.ID, "moderator blog restore", 0)
	if _, err = s.contentService.PostRevisionPage(ownerID, post.Slug, 1, 20); err != nil {
		t.Fatalf("blog history missing after restore: %v", err)
	}

	disc, _, err := s.contentService.CreateDiscussion(ownerID, content.DiscussionInput{TeamID: uuid.Nil, Title: "SQL trash discussion", Body: "retained OP"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.contentService.DeleteDiscussion(ownerID, disc.ID, "discussion delete reason"); err != nil {
		t.Fatal(err)
	}
	discussions := listing("discussions", "SQL trash discussion", 1, 1)
	if discussions.Total != 1 || discussions.Items[0]["id"] != disc.ID.String() || discussions.Items[0]["deletedBy"] != ownerID.String() {
		t.Fatalf("discussion trash listing: %+v", discussions)
	}
	req(http.MethodPost, "/admin/trash/discussions/"+disc.ID.String()+"/restore", viewerToken, map[string]string{"reason": "ordinary user bypass"}, 403)
	restoreAs(moderatorToken, "discussions", disc.ID, "moderator discussion restore", 0)
	if _, err = s.contentService.DiscussionRevisionPage(ownerID, disc.ID, 1, 20); err != nil {
		t.Fatalf("discussion history missing after restore: %v", err)
	}

	// Problem uses its established revision-backed recycle page. Contest delete
	// metadata is persisted in the current contest snapshot and audited immutably.
	slug := "trash-sql-" + uuid.NewString()[:8]
	if _, err = s.problemService.CreateProblem(ownerID, problem.ProblemInput{Slug: slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "SQL trash problem"}}, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144}); err != nil {
		t.Fatal(err)
	}
	deletedProblem, deleteErr := s.problemService.DeleteProblemWithResult(ownerID, slug, "problem delete reason")
	if deleteErr != nil {
		t.Fatal(deleteErr)
	}
	originalSlug := slug
	slug = deletedProblem.ArchivedSlug
	problems := listing("problems", "SQL trash problem", 1, 1)
	if problems.Total != 1 || problems.Items[0]["id"] != slug || problems.Items[0]["deletedBy"] != ownerID.String() {
		t.Fatalf("problem trash listing: %+v", problems)
	}
	if _, err = s.problemService.RestoreProblem(ownerID, slug, "owner bypass"); err == nil {
		t.Fatal("problem owner restored deleted record")
	}
	if _, err = s.problemService.CreateProblem(ownerID, problem.ProblemInput{Slug: originalSlug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Replacement under released slug"}}, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144}); err != nil {
		t.Fatalf("original slug was not released on archive: %v", err)
	}
	path := "/admin/trash/problems/" + slug + "/restore"
	req(http.MethodPost, path, viewerToken, map[string]string{"reason": "ordinary user bypass"}, 403)
	req(http.MethodPost, path, moderatorToken, map[string]string{"reason": "moderator problem restore"}, 200)
	if _, err = s.problemService.Problem(ownerID, slug); err != nil {
		t.Fatalf("problem not restored: %v", err)
	}

	contest, err := s.teamService.CreateContest(adminID, teamModel.ContestInput{Name: "SQL trash contest", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Format: teamModel.FormatFullyOpen, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}}, AuthorizedProblemIDs: contestProblemIDs(t, s, adminID, slug)})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.teamService.DeleteContest(adminID, contest.ID, "contest delete reason"); err != nil {
		t.Fatal(err)
	}
	contests := listing("contests", "SQL trash contest", 1, 1)
	if contests.Total != 1 || contests.Items[0]["id"] != contest.ID.String() || contests.Items[0]["deletedBy"] != adminID.String() || contests.Items[0]["reason"] != "contest delete reason" {
		t.Fatalf("contest trash listing: %+v", contests)
	}
	req(http.MethodPost, "/admin/trash/contests/"+contest.ID.String()+"/restore", viewerToken, map[string]string{"reason": "ordinary user bypass"}, 403)
	restoreAs(moderatorToken, "contests", contest.ID, "moderator contest restore", 0)
	var deletedAt string
	if err = s.stateStore.DB.QueryRow(`SELECT COALESCE(data->>'deletedAt','') FROM contest.contests WHERE id=$1`, contest.ID.String()).Scan(&deletedAt); err != nil || deletedAt != "" {
		t.Fatalf("contest not restored: deletedAt=%v err=%v", deletedAt, err)
	}
	var deletedBy, deletedReason string
	if err = s.stateStore.DB.QueryRow(`SELECT COALESCE(data->>'deletedBy',''),COALESCE(data->>'deletedReason','') FROM contest.contests WHERE id=$1`, contest.ID.String()).Scan(&deletedBy, &deletedReason); err != nil || deletedBy != "" || deletedReason != "" {
		t.Fatalf("contest deletion metadata not cleared: deletedBy=%s deletedReason=%s err=%v", deletedBy, deletedReason, err)
	}
}
