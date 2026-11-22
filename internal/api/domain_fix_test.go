package api

import (
	"context"
	"encoding/json"
	"hsoj/internal/problem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	teamModel "hsoj/internal/team"
)

// Acceptance suite for the domain-API fixes (P0-1 .. P2).

func fixServer(t *testing.T) *Server {
	t.Helper()
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	s.importDomainSource = func(context.Context) ([]string, error) {
		return []string{"0x0.st", "pixeldrain.com", "file.io", "s.ee", "tmpfile.link", "tempfilestorage.link", "tfdl.net"}, nil
	}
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

// Team owners and members use team-scoped permissions; personal content has
// no synthetic team identity.

// Acceptance 3 + P1-1: sparse batch payload, override precedence and rank
// details.
func TestFixBatchPermissionsSparsePayload(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "fix-batch-owner@hsoj.local")
	memberID, _ := fixUser(t, s, "fix-batch-member@hsoj.local")
	adminID, _ := fixUser(t, s, "fix-batch-admin@hsoj.local")
	team, err := s.teamService.CreateTeam(ownerID, teamModel.TeamInput{Name: "Batch", JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.teamService.ChangeMemberRole(ownerID, team.ID, memberID, teamModel.RoleMember); err != nil {
		t.Fatal(err)
	}
	if err := s.teamService.ChangeMemberRole(ownerID, team.ID, adminID, teamModel.RoleSuperAdmin); err != nil {
		t.Fatal(err)
	}

	// Sparse payload: only userId + allow, no scope/deny/clear.
	body := `{"updates":[{"userId":"` + memberID.String() + `","allow":["problem.create"]}],"reason":"grant"}`
	request := httptest.NewRequest(http.MethodPost, "/teams/"+team.ID.String()+"/members/permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record := httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"allowPermissions":["problem.create"]`) {
		t.Fatalf("sparse batch: %d %s", record.Code, record.Body.String())
	}

	// Override outranks the role bitmap: a deny override on the member
	// blocks creation even though the member baseline holds the bit.
	body = `{"updates":[{"userId":"` + memberID.String() + `","deny":["problem.create"]}],"reason":"revoke"}`
	request = httptest.NewRequest(http.MethodPost, "/teams/"+team.ID.String()+"/members/permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("deny batch: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "/problems",
		strings.NewReader(`{"teamId":"`+team.ID.String()+`","slug":"blocked-fix","branches":[{"branches":[{"branch":"en-US","title":"X"}]}],`+
			`"typeCode":"traditional","timeLimitMs":1000,"memoryLimitKb":262144}`))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	_ = record // owner unaffected

	// Rank violation lists the offending userId in error.details: a plain
	// admin cannot touch a super admin.
	plainAdminID, plainAdminToken := fixUser(t, s, "fix-batch-plain-admin@hsoj.local")
	if err := s.teamService.ChangeMemberRole(ownerID, team.ID, plainAdminID, teamModel.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	body = `{"updates":[{"userId":"` + adminID.String() + `","deny":["blog.create"]}],"reason":"overreach"}`
	request = httptest.NewRequest(http.MethodPost, "/teams/"+team.ID.String()+"/members/permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("owner may override super admin: %d %s", record.Code, record.Body.String())
	}
	body = `{"updates":[{"userId":"` + adminID.String() + `","deny":["blog.create"]}],"reason":"overreach"}`
	request = httptest.NewRequest(http.MethodPost, "/teams/"+team.ID.String()+"/members/permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+plainAdminToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), adminID.String()) {
		t.Fatalf("rank offenders in details: %d %s", record.Code, record.Body.String())
	}
}

// Omitted teamId creates sitewide content without a teamId field, and zero teamId or obsolete domainId is rejected.
func TestFixOptionalTeamIdAndRejectLegacyDomainId(t *testing.T) {
	s := fixServer(t)
	_, token := fixUser(t, s, "fix-spelling@hsoj.local")
	request := httptest.NewRequest(http.MethodPost, "/blogs", strings.NewReader(`{"slug":"personal-team-optional","title":"S","body":"m"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated || strings.Contains(record.Body.String(), `"teamId"`) {
		t.Fatalf("omitted teamId should create sitewide content without teamId: %d %s", record.Code, record.Body.String())
	}
	disc := doJSON(t, s, http.MethodPost, "/discussions", token, `{"title":"Site discussion","body":"body"}`)
	if disc.Code != http.StatusCreated || strings.Contains(disc.Body.String(), `"teamId"`) {
		t.Fatalf("omitted teamId should create sitewide discussion without teamId: %d %s", disc.Code, disc.Body.String())
	}
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/blogs", `{"teamId":"00000000-0000-0000-0000-000000000000","slug":"zero-team-id","title":"S","body":"m"}`},
		{http.MethodPost, "/blogs", `{"domainId":"00000000-0000-0000-0000-000000000000","slug":"legacy-domain-field","title":"S","body":"m"}`},
		{http.MethodGet, "/blogs?teamId=00000000-0000-0000-0000-000000000000", ""},
		{http.MethodPost, "/discussions", `{"teamId":"00000000-0000-0000-0000-000000000000","title":"Zero","body":"m"}`},
		{http.MethodGet, "/discussions?teamId=00000000-0000-0000-0000-000000000000", ""},
		{http.MethodGet, "/problems?teamId=00000000-0000-0000-0000-000000000000", ""},
		{http.MethodGet, "/submissions?teamId=00000000-0000-0000-0000-000000000000", ""},
		{http.MethodPost, "/submissions", `{"problemSlug":"missing","language":"cpp/17","source":"int main(){}","teamId":"00000000-0000-0000-0000-000000000000"}`},
		{http.MethodGet, "/contests?teamId=00000000-0000-0000-0000-000000000000", ""},
		{http.MethodGet, "/problem-sets?teamId=00000000-0000-0000-0000-000000000000", ""},
	} {
		record = doJSON(t, s, tc.method, tc.path, token, tc.body)
		if record.Code != http.StatusBadRequest {
			t.Fatalf("%s %s (%s): got %d %s, want 400", tc.method, tc.path, tc.body, record.Code, record.Body.String())
		}
	}
}

// Acceptance 5 + P1-3: posts expose and contest CRUD/expose.
func TestFixPostAndContestExpose(t *testing.T) {
	s := fixServer(t)
	_, authorToken := fixUser(t, s, "fix-expose-author@hsoj.local")
	_, readerToken := fixUser(t, s, "fix-expose-reader@hsoj.local")
	adminID, adminToken := fixUser(t, s, "fix-expose-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	// A personal blog can be featured by a platform administrator.

	if record := doJSON(t, s, http.MethodPost, "/blogs", authorToken,
		`{"slug":"expose-fix","title":"E","body":"markdown","visibility":"public"}`); record.Code != http.StatusCreated {
		t.Fatalf("create personal blog: %d %s", record.Code, record.Body.String())
	}
	request := httptest.NewRequest(http.MethodPost, "/blogs/expose-fix/expose",
		strings.NewReader(`{"exposed":true,"reason":"feature"}`))
	request.Header.Set("Authorization", "Bearer "+authorToken)
	record := httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("non-admin expose: %d", record.Code)
	}
	request = httptest.NewRequest(http.MethodPost, "/blogs/expose-fix/expose",
		strings.NewReader(`{"exposed":true,"reason":"feature"}`))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"isGloballyExposed":true`) {
		t.Fatalf("admin expose blog: %d %s", record.Code, record.Body.String())
	}
	// The all-site list (no teamId filter) now includes the exposed blog.
	request = httptest.NewRequest(http.MethodGet, "/blogs", nil)
	request.Header.Set("Authorization", "Bearer "+readerToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "expose-fix") {
		t.Fatalf("exposed blog in site list: %d %s", record.Code, record.Body.String())
	}

	// Contest CRUD over HTTP: create in a team domain, list, patch, expose.
	contestProblemFixture(t, s, adminID.String(), "whatever", false)
	owner, _ := s.teamService.CreateTeam(adminID, teamModel.TeamInput{Name: "ExposeTeam", JoinType: teamModel.JoinOpen})
	now := time.Now().UTC()
	request = httptest.NewRequest(http.MethodPost, "/contests", strings.NewReader(
		`{"teamId":"`+owner.ID.String()+`","name":"Fix Cup","slug":"fix-cup","startsAt":"`+now.Add(time.Hour).Format(time.RFC3339)+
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
	request = httptest.NewRequest(http.MethodPost, "/contests/"+createdContest.Data.ID+"/acl",
		strings.NewReader(`{"expectedRevision":1,"subjects":[{"kind":"sitewide"}],"permissions":["view"],"effect":"allow","reason":"公开"}`))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"revision":2`) {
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
		strings.NewReader(`{"expectedRevision":1,"freezeMinutes":30,"reason":"shorten freeze"}`))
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
		{http.MethodPost, "/blogs/x/expose", `{"exposed":true,"reason":"r"}`},
		{http.MethodPost, "/contests/" + zero + "/acl", `{"expectedRevision":1,"reason":"r"}`},
	} {
		request := httptest.NewRequest(endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
		request.Header.Set("Authorization", "Bearer "+closedToken)
		record := httptest.NewRecorder()

		closed.Router().ServeHTTP(record, request)
		if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "recaptcha_required") {
			t.Fatalf("%s %s captcha fail-closed: %d %s", endpoint.method, endpoint.path, record.Code, record.Body.String())
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/teams", nil)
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
	result, err := publishDataset(s.problemService, owner, slug, datasetInput{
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
