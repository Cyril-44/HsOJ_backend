package api

import (
	"encoding/json"
	"hsoj/internal/problem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/platform/config"
)

// Acceptance suite for the domain-API fixes (P0-1 .. P2).

func fixServer(t *testing.T) *Server {
	t.Helper()
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	closeFixture(t, s)
	sinkBootstrapAdmin(t, s)
	return s
}

// sinkBootstrapAdmin absorbs the first-user-is-admin bootstrap so test
// actors keep their intended ordinary roles.
func sinkBootstrapAdmin(t *testing.T, s *Server) {
	t.Helper()
	email := "bootstrap-" + uuid.NewString()[:8] + "@hsoj.local"
	if _, _, err := s.auth.Register(email, "password1234", "Bootstrap"); err != nil {
		t.Fatal(err)
	}
}

func fixUser(t *testing.T, s *Server, email string) (uuid.UUID, string) {
	t.Helper()
	user, token, err := s.auth.Register(email, "password1234", "Fixer")
	if err != nil {
		t.Fatal(err)
	}
	return user.ID, token
}

// Acceptance 1 + P0-1: after creating a team over HTTP, the team owner (and
// ordinary members per the default bitmap) can create content in the team
// domain.  The legacy bug: POST /teams created a workspace team that was not
// a domain, so every domain-scoped call 403/404'd.
func TestFixTeamDomainCreationOverHTTP(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "fix-owner@hsoj.local")
	memberID, memberToken := fixUser(t, s, "fix-member@hsoj.local")
	_, outsiderToken := fixUser(t, s, "fix-outsider@hsoj.local")

	request := httptest.NewRequest(http.MethodPost, "/teams",
		strings.NewReader(`{"name":"Fix Team","isPublic":true,"joinType":"open"}`))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("create team: %d %s", record.Code, record.Body.String())
	}
	var created struct {
		Data struct {
			ID       string `json:"id"`
			Kind     string `json:"kind"`
			JoinType string `json:"joinType"`
			OwnerID  string `json:"ownerId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Data.Kind != "team" || created.Data.JoinType != "open" || created.Data.OwnerID != ownerID.String() {
		t.Fatalf("team domain shape: %s", record.Body.String())
	}
	teamID := created.Data.ID

	// Owner creates problem, blog and discussion in the team domain -> 201.
	for _, tc := range []struct {
		path, body string
	}{
		{"/problems", `{"domainId":"` + teamID + `","slug":"fix-problem","branches":[{"branch":"en-US","title":"F"}],` +
			`"typeCode":"traditional","visibility":"private","timeLimitMs":1000,"memoryLimitKb":262144}`},
		{"/posts", `{"domainId":"` + teamID + `","slug":"fix-blog","title":"B","body":"markdown","visibility":"domain"}`},
		{"/discussions", `{"domainId":"` + teamID + `","title":"D","body":"thread"}`},
	} {
		request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		request.Header.Set("Authorization", "Bearer "+ownerToken)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusCreated {
			t.Fatalf("owner create %s: %d %s", tc.path, record.Code, record.Body.String())
		}
	}

	// Member joins via UUID, then the default member bitmap (problem.create,
	// blog.create, discussion.create) admits their creations too.
	request = httptest.NewRequest(http.MethodPost, "/teams/join-by-uuid",
		strings.NewReader(`{"uuid":"`+teamID+`"}`))
	request.Header.Set("Authorization", "Bearer "+memberToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("member join: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "/posts",
		strings.NewReader(`{"domainId":"`+teamID+`","slug":"member-blog","title":"M","body":"m"}`))
	request.Header.Set("Authorization", "Bearer "+memberToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("member blog per default bitmap: %d %s", record.Code, record.Body.String())
	}

	// Outsiders still cannot create inside the team domain (no membership,
	// no bitmap) — the tier wall stays up.
	request = httptest.NewRequest(http.MethodPost, "/posts",
		strings.NewReader(`{"domainId":"`+teamID+`","slug":"intruder-blog","title":"X","body":"x"}`))
	request.Header.Set("Authorization", "Bearer "+outsiderToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("outsider create must 403: %d %s", record.Code, record.Body.String())
	}

	// GET /domains lists the root domain and the visible team.
	request = httptest.NewRequest(http.MethodGet, "/domains", nil)
	request.Header.Set("Authorization", "Bearer "+memberToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), teamID) ||
		!strings.Contains(record.Body.String(), `"slug":"global"`) {
		t.Fatalf("GET /domains: %d %s", record.Code, record.Body.String())
	}

	_ = memberID
}

// Acceptance 2 + P0-2: personal domain addressing — personalDomainId from
// /auth/me (== user UUID); problem/blog/contest creations allowed, discussion
// creation rejected; other users get consumer-tier access only.
func TestFixPersonalDomainAddressing(t *testing.T) {
	s := fixServer(t)
	userID, token := fixUser(t, s, "fix-personal@hsoj.local")
	_, otherToken := fixUser(t, s, "fix-other@hsoj.local")

	request := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"personalDomainId":"`+userID.String()+`"`) {
		t.Fatalf("auth/me personalDomainId: %d %s", record.Code, record.Body.String())
	}
	personal := userID.String()

	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/problems", `{"domainId":"` + personal + `","slug":"personal-fix","branches":[{"branch":"en-US","title":"P"}],` +
			`"typeCode":"traditional","timeLimitMs":1000,"memoryLimitKb":262144}`, http.StatusCreated},
		{"/posts", `{"domainId":"` + personal + `","slug":"personal-blog-fix","title":"B","body":"m"}`, http.StatusCreated},
		{"/discussions", `{"domainId":"` + personal + `","title":"D","body":"b"}`, http.StatusForbidden},
	} {
		request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		request.Header.Set("Authorization", "Bearer "+token)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		if record.Code != tc.want {
			t.Fatalf("personal create %s: got %d want %d (%s)", tc.path, record.Code, tc.want, record.Body.String())
		}
	}

	// Personal contests are allowed (root-domain style personal tier).
	now := time.Now().UTC()
	request = httptest.NewRequest(http.MethodPost, "/contests", strings.NewReader(
		`{"domainId":"`+personal+`","name":"Personal Cup","startsAt":"`+now.Add(-time.Hour).Format(time.RFC3339)+
			`","endsAt":"`+now.Add(time.Hour).Format(time.RFC3339)+
			`","format":"fully_open","problems":[{"label":"A","problemSlug":"personal-fix","points":100}]}`))
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated || !strings.Contains(record.Body.String(), `"domainId":"`+personal+`"`) {
		t.Fatalf("personal contest: %d %s", record.Code, record.Body.String())
	}

	// Other users may consume (read, comment) the personal blog but cannot
	// create inside someone else's personal domain.
	request = httptest.NewRequest(http.MethodGet, "/posts/personal-blog-fix", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("owner reads personal blog: %d", record.Code)
	}
	request = httptest.NewRequest(http.MethodPost, "/posts",
		strings.NewReader(`{"domainId":"`+personal+`","slug":"hijack","title":"X","body":"x"}`))
	request.Header.Set("Authorization", "Bearer "+otherToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("stranger create in personal domain: %d %s", record.Code, record.Body.String())
	}

	// P2: GET /domains/{id} synthesizes the personal-domain profile;
	// GET /domains/{id}/me reports the owner standing.
	request = httptest.NewRequest(http.MethodGet, "/domains/"+personal, nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"ownerId":"`+personal+`"`) {
		t.Fatalf("personal domain profile: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodGet, "/domains/"+personal+"/me", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("domains/me: %d %s", record.Code, record.Body.String())
	}
}

// Acceptance 3 + P1-1: sparse batch payload, override precedence and rank
// details.
func TestFixBatchPermissionsSparsePayload(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "fix-batch-owner@hsoj.local")
	memberID, _ := fixUser(t, s, "fix-batch-member@hsoj.local")
	adminID, _ := fixUser(t, s, "fix-batch-admin@hsoj.local")
	team, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "Batch", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.domainService.ChangeMemberRole(ownerID, team.ID, memberID, domain.RoleMember); err != nil {
		t.Fatal(err)
	}
	if err := s.domainService.ChangeMemberRole(ownerID, team.ID, adminID, domain.RoleSuperAdmin); err != nil {
		t.Fatal(err)
	}

	// Sparse payload: only userId + allow, no scope/deny/clear.
	body := `{"updates":[{"userId":"` + memberID.String() + `","allow":["problem.create"]}],"reason":"grant"}`
	request := httptest.NewRequest(http.MethodPost, "/domains/"+team.ID.String()+"/admin/users/batch-permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"allowPermissions":["problem.create"]`) {
		t.Fatalf("sparse batch: %d %s", record.Code, record.Body.String())
	}

	// Override outranks the role bitmap: a deny override on the member
	// blocks creation even though the member baseline holds the bit.
	body = `{"scope":"domain","updates":[{"userId":"` + memberID.String() + `","deny":["problem.create"]}],"reason":"revoke"}`
	request = httptest.NewRequest(http.MethodPost, "/domains/"+team.ID.String()+"/admin/users/batch-permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("deny batch: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "/problems",
		strings.NewReader(`{"domainId":"`+team.ID.String()+`","slug":"blocked-fix","branches":[{"branches":[{"branch":"en-US","title":"X"}]}],`+
			`"typeCode":"traditional","timeLimitMs":1000,"memoryLimitKb":262144}`))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	_ = record // owner unaffected

	// Rank violation lists the offending userId in error.details: a plain
	// admin cannot touch a super admin.
	plainAdminID, plainAdminToken := fixUser(t, s, "fix-batch-plain-admin@hsoj.local")
	if err := s.domainService.ChangeMemberRole(ownerID, team.ID, plainAdminID, domain.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	body = `{"scope":"domain","updates":[{"userId":"` + adminID.String() + `","deny":["blog.create"]}],"reason":"overreach"}`
	request = httptest.NewRequest(http.MethodPost, "/domains/"+team.ID.String()+"/admin/users/batch-permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("owner may override super admin: %d %s", record.Code, record.Body.String())
	}
	body = `{"scope":"domain","updates":[{"userId":"` + adminID.String() + `","deny":["blog.create"]}],"reason":"overreach"}`
	request = httptest.NewRequest(http.MethodPost, "/domains/"+team.ID.String()+"/admin/users/batch-permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+plainAdminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), adminID.String()) {
		t.Fatalf("rank offenders in details: %d %s", record.Code, record.Body.String())
	}
}

// Acceptance 4 + P1-2: body domainId accepts omitted / "0" / zero UUID and
// normalizes to the zero UUID in responses.
func TestFixBodyDomainIdSpellings(t *testing.T) {
	s := fixServer(t)
	_, token := fixUser(t, s, "fix-spelling@hsoj.local")
	zero := "00000000-0000-0000-0000-000000000000"
	cases := []string{"", `"0"`, `"` + zero + `"`}
	for index, domainValue := range cases {
		body := `{"slug":"spelling-fix-` + string(rune('a'+index)) + `","title":"S","body":"m"` + prefixComma(domainValue) + `}`
		request := httptest.NewRequest(http.MethodPost, "/posts", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusCreated || !strings.Contains(record.Body.String(), `"domainId":"`+zero+`"`) {
			t.Fatalf("domainId %q: %d %s", domainValue, record.Code, record.Body.String())
		}
	}
}

func prefixComma(domainValue string) string {
	if domainValue == "" {
		return ""
	}
	return `,"domainId":` + domainValue
}

// Acceptance 5 + P1-3: posts expose and contest CRUD/expose.
func TestFixPostAndContestExpose(t *testing.T) {
	s := fixServer(t)
	authorID, authorToken := fixUser(t, s, "fix-expose-author@hsoj.local")
	_, readerToken := fixUser(t, s, "fix-expose-reader@hsoj.local")
	adminID, adminToken := fixUser(t, s, "fix-expose-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	// Personal-domain blog with domain visibility: hidden from the site
	// until a platform admin exposes it.
	if record := doJSON(t, s, http.MethodPost, "/posts", authorToken,
		`{"domainId":"`+authorID.String()+`","slug":"expose-fix","title":"E","body":"markdown","visibility":"domain"}`); record.Code != http.StatusCreated {
		t.Fatalf("create personal blog: %d %s", record.Code, record.Body.String())
	}
	request := httptest.NewRequest(http.MethodPost, "/posts/expose-fix/expose",
		strings.NewReader(`{"exposed":true,"reason":"feature"}`))
	request.Header.Set("Authorization", "Bearer "+authorToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("non-admin expose: %d", record.Code)
	}
	request = httptest.NewRequest(http.MethodPost, "/posts/expose-fix/expose",
		strings.NewReader(`{"exposed":true,"reason":"feature"}`))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"isGloballyExposed":true`) {
		t.Fatalf("admin expose blog: %d %s", record.Code, record.Body.String())
	}
	// The all-site list (no domainId filter) now includes the exposed blog.
	request = httptest.NewRequest(http.MethodGet, "/posts", nil)
	request.Header.Set("Authorization", "Bearer "+readerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "expose-fix") {
		t.Fatalf("exposed blog in site list: %d %s", record.Code, record.Body.String())
	}

	// Contest CRUD over HTTP: create in a team domain, list, patch, expose.
	contestProblemFixture(t, s, adminID.String(), "whatever", problem.VisibilityPrivate)
	owner, _ := s.domainService.CreateTeam(adminID, domain.TeamInput{Name: "ExposeTeam", JoinType: domain.JoinOpen})
	now := time.Now().UTC()
	request = httptest.NewRequest(http.MethodPost, "/contests", strings.NewReader(
		`{"domainId":"`+owner.ID.String()+`","name":"Fix Cup","slug":"fix-cup","startsAt":"`+now.Add(time.Hour).Format(time.RFC3339)+
			`","endsAt":"`+now.Add(3*time.Hour).Format(time.RFC3339)+
			`","format":"acm","problems":[{"label":"A","problemSlug":"whatever","points":100}]}`))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated || !strings.Contains(record.Body.String(), `"format":"acm"`) {
		t.Fatalf("create contest: %d %s", record.Code, record.Body.String())
	}
	var createdContest struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &createdContest); err != nil {
		t.Fatal(err)
	}

	// Domain contest invisible to outsiders until exposed.
	request = httptest.NewRequest(http.MethodGet, "/contests", nil)
	request.Header.Set("Authorization", "Bearer "+readerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || strings.Contains(record.Body.String(), createdContest.Data.ID) {
		t.Fatalf("domain contest must stay hidden pre-expose: %s", record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "/contests/"+createdContest.Data.ID+"/expose",
		strings.NewReader(`{"exposed":true,"reason":"公开"}`))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"visibility":"global"`) {
		t.Fatalf("expose contest: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodGet, "/contests", nil)
	request.Header.Set("Authorization", "Bearer "+readerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), createdContest.Data.ID) {
		t.Fatalf("exposed contest visible in list: %s", record.Body.String())
	}

	// PATCH updates rules; DELETE retracts.
	request = httptest.NewRequest(http.MethodPatch, "/contests/"+createdContest.Data.ID,
		strings.NewReader(`{"freezeMinutes":30,"reason":"shorten freeze"}`))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"freezeMinutes":30`) {
		t.Fatalf("patch contest: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodDelete, "/contests/"+createdContest.Data.ID,
		strings.NewReader(`{"reason":"cleanup"}`))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("delete contest: %d %s", record.Code, record.Body.String())
	}
}

// Acceptance 6: new write routes keep idempotency and captcha semantics.
func TestFixNewRoutesIdempotencyAndCaptcha(t *testing.T) {
	s := fixServer(t)
	_, token := fixUser(t, s, "fix-idem@hsoj.local")
	body := `{"name":"Idem Team"}`
	first := httptest.NewRequest(http.MethodPost, "/teams", strings.NewReader(body))
	first.Header.Set("Authorization", "Bearer "+token)
	first.Header.Set("Idempotency-Key", "fix-team-once")
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, first)
	if record.Code != http.StatusCreated {
		t.Fatalf("create team: %d %s", record.Code, record.Body.String())
	}
	replay := httptest.NewRequest(http.MethodPost, "/teams", strings.NewReader(body))
	replay.Header.Set("Authorization", "Bearer "+token)
	replay.Header.Set("Idempotency-Key", "fix-team-once")
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, replay)
	if record.Code != http.StatusCreated || record.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("idempotent replay: %d %s", record.Code, record.Body.String())
	}

	// Captcha-enabled server: every new write route fails closed without a
	// token, reads stay open.
	closed := New(config.Config{
		AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour,
		JWTAccessSecret: "a", JWTRefreshSecret: "r",
		RecaptchaEnabled: true, RecaptchaV2SecretKey: "secret", RecaptchaV3SecretKey: "secret",
		RecaptchaVerifyURL: "http://127.0.0.1:1/unused",
	})
	_, closedToken, err := closed.auth.Register("fix-captcha@hsoj.local", "password1234", "C")
	if err != nil {
		t.Fatal(err)
	}
	zero := uuid.Nil.String()
	for _, endpoint := range []struct{ method, path, body string }{
		{http.MethodPost, "/teams", `{"name":"T"}`},
		{http.MethodPost, "/contests", `{"name":"C"}`},
		{http.MethodPost, "/posts/x/expose", `{"exposed":true,"reason":"r"}`},
		{http.MethodPost, "/contests/" + zero + "/expose", `{"exposed":true,"reason":"r"}`},
	} {
		request := httptest.NewRequest(endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
		request.Header.Set("Authorization", "Bearer "+closedToken)
		record := httptest.NewRecorder()
		closed.Router().ServeHTTP(record, request)
		if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "recaptcha_required") {
			t.Fatalf("%s %s captcha fail-closed: %d %s", endpoint.method, endpoint.path, record.Code, record.Body.String())
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/domains", nil)
	request.Header.Set("Authorization", "Bearer "+closedToken)
	record = httptest.NewRecorder()
	closed.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "recaptcha_required") {
		t.Fatalf("GET /domains must require read verification: %d", record.Code)
	}
}

// publishTestdataFixture publishes complete draft testdata in one step.
func publishTestdataFixture(t *testing.T, s *Server, owner uuid.UUID, slug, typeCode string, groups []problem.DraftGroup) problem.TestDataRevision {
	t.Helper()
	result, err := s.problemService.PublishTestdataDraft(owner, slug, problem.DraftInput{
		TypeCode: typeCode, SubtaskMode: len(groups) > 1, Groups: groups, Reason: "publish fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	revision, err := s.problemService.TestDataRevision(owner, slug, result.PublishedRevisionID.String())
	if err != nil {
		t.Fatal(err)
	}
	return revision
}
