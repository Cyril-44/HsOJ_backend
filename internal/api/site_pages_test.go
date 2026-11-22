package api

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/content"
	"hsoj/internal/platform/config"
)

func TestSitePagesAnonymousReadAndValidation(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	closeFixture(t, s)
	admin, _, err := s.auth.Register("site-pages-"+uuid.NewString()+"@example.test", "password1234", "Page Admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.contentService.CreatePost(admin.ID, content.PostInput{Slug: "about-en", Title: "About", Body: "Current page body", Visibility: content.VisibilityPublic}); err != nil {
		t.Fatal(err)
	}
	ordinary, _ := registerContentUser(t, s, "site-page-ordinary@example.test")
	if _, _, err := s.contentService.CreatePost(ordinary, content.PostInput{Slug: "terms-of-service-en", Title: "Not reserved", Body: "Ordinary user content", Visibility: content.VisibilityPublic}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.contentService.CreatePost(ordinary, content.PostInput{Slug: "ordinary-blog", Title: "Ordinary blog", Body: "Private to endpoint", Visibility: content.VisibilityPublic}); err != nil {
		t.Fatal(err)
	}

	record := doJSON(t, s, http.MethodGet, "/site-pages/about?locale=en-US", "", "")
	if record.Code != http.StatusOK {
		t.Fatalf("anonymous site page: %d %s", record.Code, record.Body.String())
	}
	if got := record.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var envelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Data) != 2 || string(envelope.Data["title"]) != `"About"` || string(envelope.Data["body"]) != `"Current page body"` {
		t.Fatalf("unexpected site page data: %s", record.Body.String())
	}

	for _, tc := range []struct {
		path string
		code int
	}{
		{"/site-pages/about", http.StatusBadRequest},
		{"/site-pages/about?locale=fr-FR", http.StatusBadRequest},
		{"/site-pages/unknown?locale=en-US", http.StatusNotFound},
		{"/site-pages/disclaimer?locale=en-US", http.StatusNotFound},       // recognized page, no document
		{"/site-pages/terms-of-service?locale=en-US", http.StatusNotFound}, // ordinary author's reserved slug
	} {
		record = doJSON(t, s, http.MethodGet, tc.path, "", "")
		if record.Code != tc.code {
			t.Errorf("GET %s: got %d %s, want %d", tc.path, record.Code, record.Body.String(), tc.code)
		}
	}

	record = doJSON(t, s, http.MethodGet, "/blogs/ordinary-blog", "", "")
	if record.Code != http.StatusUnauthorized {
		t.Fatalf("ordinary blog endpoint must still require authentication: %d %s", record.Code, record.Body.String())
	}
	if err := s.auth.SetActive(admin.ID, false); err != nil {
		t.Fatal(err)
	}
	record = doJSON(t, s, http.MethodGet, "/site-pages/about?locale=en-US", "", "")
	if record.Code != http.StatusNotFound {
		t.Fatalf("suspended administrator must not retain public-page eligibility: %d %s", record.Code, record.Body.String())
	}
}

func TestSitePagesSQLReadRequiresEligibleAdminAuthor(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with isolated LIVE_DATABASE_URL")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "site-page-sql-access", JWTRefreshSecret: "site-page-sql-refresh"})
	t.Cleanup(func() {
		s.translator.Close()
		if s.stateStore != nil && s.stateStore.DB != nil {
			_ = s.stateStore.DB.Close()
		}
	})

	db := s.stateStore.DB
	adminID, ordinaryID := uuid.New(), uuid.New()
	adminEmail := "site-page-admin-" + adminID.String() + "@example.test"
	ordinaryEmail := "site-page-user-" + ordinaryID.String() + "@example.test"
	for _, user := range []struct {
		id    uuid.UUID
		email string
		role  string
	}{{adminID, adminEmail, "admin"}, {ordinaryID, ordinaryEmail, "user"}} {
		if _, err := db.Exec(`INSERT INTO auth.users(id,email,display_name,password_hash,role,is_active) VALUES($1,$2,'site page test','unused',$3,true)`, user.id, user.email, user.role); err != nil {
			t.Fatal(err)
		}
	}
	postIDs := []uuid.UUID{}
	defer func() {
		for _, id := range postIDs {
			_, _ = db.Exec(`UPDATE content.posts SET deleted_at=now() WHERE id=$1 AND deleted_at IS NULL`, id.String())
		}
	}()

	insertPost := func(id uuid.UUID, author, teamID uuid.UUID, slug, visibility, moderation string, logicallyDeleted bool) {
		t.Helper()
		post := content.Post{ID: id, TeamID: teamID, AuthorID: author, Slug: slug, Title: "SQL " + slug, Body: "SQL body", Visibility: content.Visibility(visibility), ModerationState: content.ModerationState(moderation)}
		if logicallyDeleted {
			deletedAt := time.Now().UTC()
			post.DeletedAt = &deletedAt
		}
		raw, err := json.Marshal(post)
		if err != nil {
			t.Fatal(err)
		}
		if teamID == uuid.Nil && strings.Contains(string(raw), `"teamId"`) {
			t.Fatalf("sitewide post JSON must omit teamId: %s", raw)
		}
		if _, err := db.Exec(`INSERT INTO content.posts(parent_id,id,data,deleted_at) VALUES('', $1, $2::jsonb, NULL)`, id.String(), raw); err != nil {
			t.Fatal(err)
		}
		postIDs = append(postIDs, id)
	}
	insertPost(adminID, adminID, uuid.Nil, "about-cn", "public", "published", false)
	insertPost(ordinaryID, ordinaryID, uuid.Nil, "terms-of-service-cn", "public", "published", false)
	privateID := uuid.New()
	insertPost(privateID, adminID, uuid.Nil, "privacy-policy-cn", "private", "published", false)
	hiddenID := uuid.New()
	insertPost(hiddenID, adminID, uuid.Nil, "disclaimer-cn", "public", "published", true)
	insertPost(uuid.New(), adminID, uuid.Nil, "about-en", "public", "hidden", false)
	insertPost(uuid.New(), adminID, uuid.New(), "terms-of-service-en", "public", "published", false)

	for _, tc := range []struct {
		page string
		code int
	}{{"about?locale=zh-CN", http.StatusOK}, {"terms-of-service?locale=zh-CN", http.StatusNotFound}, {"privacy-policy?locale=zh-CN", http.StatusNotFound}, {"disclaimer?locale=zh-CN", http.StatusNotFound}, {"about?locale=en-US", http.StatusNotFound}, {"terms-of-service?locale=en-US", http.StatusNotFound}} {
		record := doJSON(t, s, http.MethodGet, "/site-pages/"+tc.page, "", "")
		if record.Code != tc.code {
			t.Errorf("SQL page %s: got %d %s, want %d", tc.page, record.Code, record.Body.String(), tc.code)
		}
	}
}
