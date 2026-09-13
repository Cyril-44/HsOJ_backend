package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
)

func mustUUID(raw string) uuid.UUID {
	id, err := uuid.Parse(raw)
	if err != nil {
		panic(err)
	}
	return id
}

func domainTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	sinkBootstrapAdmin(t, s)
	owner, _, err := s.auth.Register("domain-owner@example.com", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	return s, owner.ID.String()
}

func registerDomainUser(t *testing.T, s *Server, email string) (string, string) {
	t.Helper()
	user, token, err := s.auth.Register(email, "password1234", "User")
	if err != nil {
		t.Fatal(err)
	}
	return user.ID.String(), token
}

func TestJoinTeamByUUIDRoute(t *testing.T) {
	s, ownerID := domainTestServer(t)
	ownerToken := loginDomainUser(t, s, "domain-owner@example.com")
	userID, token := registerDomainUser(t, s, "joiner@example.com")

	// Create an open public team through the service (the owner is the only
	// HTTP-independent seam for team creation in this slice).
	team, err := s.domainService.CreateTeam(mustUUID(ownerID), domain.TeamInput{
		Name: "Open Team", IsPublic: true, JoinType: domain.JoinOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/teams/join-by-uuid",
		strings.NewReader(`{"uuid":"`+team.ID.String()+`"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"status":"joined"`) {
		t.Fatalf("join open team: %d %s", record.Code, record.Body.String())
	}
	if !s.domainService.IsMember(team.ID, mustUUID(userID)) {
		t.Fatal("joiner must be a member after joining")
	}

	// Closed teams reject joins with a stable error code.
	closed, err := s.domainService.CreateTeam(mustUUID(ownerID), domain.TeamInput{
		Name: "Closed Team", IsPublic: true, JoinType: domain.JoinClosed,
	})
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPost, "/teams/join-by-uuid",
		strings.NewReader(`{"uuid":"`+closed.ID.String()+`"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "join_closed") {
		t.Fatalf("closed join: %d %s", record.Code, record.Body.String())
	}

	// Blacklist is permanent even after the team switches to open joins.
	if err := s.domainService.Blacklist(team.ID, mustUUID(ownerID), mustUUID(userID), "abuse"); err != nil {
		t.Fatal(err)
	}
	if err := s.domainService.SetJoinType(team.ID, domain.JoinOpen); err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPost, "/teams/join-by-uuid",
		strings.NewReader(`{"uuid":"`+team.ID.String()+`"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "domain_blacklisted") {
		t.Fatalf("blacklisted join must fail permanently: %d %s", record.Code, record.Body.String())
	}

	// Unknown UUIDs are 404s and unauthenticated calls are rejected.
	request = httptest.NewRequest(http.MethodPost, "/teams/join-by-uuid",
		strings.NewReader(`{"uuid":"`+mustUUID(ownerID).String()+`"}`))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusNotFound {
		t.Fatalf("non-team uuid: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "/teams/join-by-uuid",
		strings.NewReader(`{"uuid":"`+team.ID.String()+`"}`))
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated join: %d %s", record.Code, record.Body.String())
	}
}

func TestBatchPermissionsRoute(t *testing.T) {
	s, ownerID := domainTestServer(t)
	team, err := s.domainService.CreateTeam(mustUUID(ownerID), domain.TeamInput{
		Name: "Administered", IsPublic: true, JoinType: domain.JoinInvite,
	})
	if err != nil {
		t.Fatal(err)
	}
	adminID, adminToken := registerDomainUser(t, s, "team-admin@example.com")
	superID, _ := registerDomainUser(t, s, "team-super@example.com")
	memberID, _ := registerDomainUser(t, s, "team-member@example.com")
	for id, role := range map[string]domain.Role{
		adminID: domain.RoleAdmin, superID: domain.RoleSuperAdmin, memberID: domain.RoleMember,
	} {
		if err := s.domainService.ChangeMemberRole(mustUUID(ownerID), team.ID, mustUUID(id), role); err != nil {
			t.Fatal(err)
		}
	}

	// The domain admin denies one member permission via the batch endpoint.
	body := `{"scope":"domain","reason":"mute spam","updates":[` +
		`{"userId":"` + memberID + `","deny":["blog.create","discussion.reply"]}]}`
	request := httptest.NewRequest(http.MethodPost, "/domains/"+team.ID.String()+"/admin/users/batch-permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	// Permission codes come back in stable bit order.
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"denyPermissions":["discussion.reply","blog.create"]`) {
		t.Fatalf("batch deny: %d %s", record.Code, record.Body.String())
	}
	if s.domainService.Authorized(mustUUID(memberID), team.ID, domain.PermBlogCreate) {
		t.Fatal("denied permission must evaluate to denied")
	}

	// Hierarchy violations list the offending users and change nothing.
	body = `{"scope":"domain","reason":"overreach","updates":[` +
		`{"userId":"` + memberID + `","clear":["blog.create"]},` +
		`{"userId":"` + superID + `","deny":["blog.create"]}]}`
	request = httptest.NewRequest(http.MethodPost, "/domains/"+team.ID.String()+"/admin/users/batch-permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "permission_hierarchy_violation") ||
		!strings.Contains(record.Body.String(), superID) {
		t.Fatalf("hierarchy violation: %d %s", record.Code, record.Body.String())
	}
	if s.domainService.Authorized(mustUUID(memberID), team.ID, domain.PermBlogCreate) {
		t.Fatal("rejected batch must not apply its valid entry")
	}

	// Conflicting masks mirror the database CHECK constraint.
	body = `{"scope":"domain","reason":"conflict","updates":[` +
		`{"userId":"` + memberID + `","allow":["blog.create"],"deny":["blog.create"]}]}`
	request = httptest.NewRequest(http.MethodPost, "/domains/"+team.ID.String()+"/admin/users/batch-permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusBadRequest || !strings.Contains(record.Body.String(), "conflicting_masks") {
		t.Fatalf("conflicting masks: %d %s", record.Code, record.Body.String())
	}

	// Site-wide scope stays reserved for platform/root admins.
	body = `{"scope":"global","reason":"site ban","updates":[` +
		`{"userId":"` + memberID + `","deny":["submission.create"]}]}`
	request = httptest.NewRequest(http.MethodPost, "/domains/"+team.ID.String()+"/admin/users/batch-permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("domain admin global scope: %d %s", record.Code, record.Body.String())
	}

	// Ordinary members cannot administrate at all.
	_, memberToken := registerDomainUser(t, s, "team-outsider@example.com")
	body = `{"scope":"domain","reason":"self service","updates":[` +
		`{"userId":"` + memberID + `","allow":["problem.manage"]}]}`
	request = httptest.NewRequest(http.MethodPost, "/domains/"+team.ID.String()+"/admin/users/batch-permissions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+memberToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("outsider batch: %d %s", record.Code, record.Body.String())
	}
}

// contestProblemFixture creates a published problem with one testcase,
// returning the published testdata for result application.
func contestProblemFixture(t *testing.T, s *Server, ownerID, slug string, visibility problem.Visibility) problem.TestDataRevision {
	t.Helper()
	created, err := s.problemService.CreateProblem(mustUUID(ownerID), problem.ProblemInput{
		Slug: slug, Locale: "en-US", Title: "Task " + slug, TypeCode: "traditional",
		Visibility: visibility, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	published, err := s.problemService.PublishRevision(mustUUID(ownerID), slug, created.CurrentRevision.ID, "publish contest fixture")
	if err != nil {
		t.Fatal(err)
	}
	testdata, err := s.problemService.CreateTestData(mustUUID(ownerID), slug, problem.TestDataInput{
		ProblemRevisionID: &published.CurrentRevision.ID,
		Groups: []problem.GroupInput{{
			Name: "samples", Cases: []problem.CaseInput{{
				Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"},
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishedTestdata, err := s.problemService.PublishTestData(mustUUID(ownerID), slug, testdata.ID.String(), "publish contest testdata")
	if err != nil {
		t.Fatal(err)
	}
	return publishedTestdata
}

func TestContestSubmitAndScoreboardRoutes(t *testing.T) {
	s, ownerID := domainTestServer(t)
	testdata := contestProblemFixture(t, s, ownerID, "contest-task", problem.VisibilityPublic)
	contestProblemFixture(t, s, ownerID, "contest-secret", problem.VisibilityPrivate)

	team, err := s.domainService.CreateTeam(mustUUID(ownerID), domain.TeamInput{
		Name: "Contest Team", IsPublic: true, JoinType: domain.JoinOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	contest, err := s.domainService.CreateContest(mustUUID(ownerID), domain.ContestInput{
		DomainID: team.ID, Name: "Open Cup", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format: domain.FormatFullyOpen,
		Problems: []domain.ContestProblem{
			{Label: "A", ProblemSlug: "contest-task", Points: 100},
			{Label: "B", ProblemSlug: "contest-secret", Points: 100},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	contenderID, contenderToken := registerDomainUser(t, s, "contender@example.com")
	peerID, peerToken := registerDomainUser(t, s, "peer@example.com")
	for id := range map[string]struct{}{contenderID: {}, peerID: {}} {
		if _, err := s.domainService.JoinByUUID(mustUUID(id), team.ID, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.domainService.Register(mustUUID(contenderID), contest.ID, ""); err != nil {
		t.Fatal(err)
	}

	// Unregistered users are stopped by the registration gate.
	request := httptest.NewRequest(http.MethodPost, "/contests/"+contest.ID.String()+"/submit",
		strings.NewReader(`{"problemLabel":"A","language":"python3","source":"print(2)"}`))
	request.Header.Set("Authorization", "Bearer "+peerToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	// Non-open formats reject unregistered submissions with a 409 conflict.
	if record.Code != http.StatusConflict || !strings.Contains(record.Body.String(), "not_registered") {
		t.Fatalf("unregistered submit: %d %s", record.Code, record.Body.String())
	}

	// Registered contestant submits the public problem...
	request = httptest.NewRequest(http.MethodPost, "/contests/"+contest.ID.String()+"/submit",
		strings.NewReader(`{"problemLabel":"A","language":"python3","source":"print(2)"}`))
	request.Header.Set("Authorization", "Bearer "+contenderToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusAccepted || !strings.Contains(record.Body.String(), `"contestId":"`+contest.ID.String()+`"`) {
		t.Fatalf("contest submit: %d %s", record.Code, record.Body.String())
	}
	var submission struct {
		Data struct {
			ID              string `json:"id"`
			CurrentRevision struct {
				JobID string `json:"jobId"`
				RunID string `json:"runId"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &submission); err != nil {
		t.Fatal(err)
	}

	// ...and the temporary privilege grants access to the private problem B.
	request = httptest.NewRequest(http.MethodPost, "/contests/"+contest.ID.String()+"/submit",
		strings.NewReader(`{"problemLabel":"B","language":"python3","source":"print(2)"}`))
	request.Header.Set("Authorization", "Bearer "+contenderToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusAccepted {
		t.Fatalf("private problem bypass submit: %d %s", record.Code, record.Body.String())
	}

	// Judge the first submission and check the derived scoreboard.
	if err := s.judgeService.ApplyResult(judge.JobResult{
		JobID: submission.Data.CurrentRevision.JobID, RunID: submission.Data.CurrentRevision.RunID, Attempt: 1,
		Verdict: "Accepted", Score: 100, CaseCount: 1, TotalTimeMS: 4, PeakMemoryKB: 64,
		CaseResults: []judge.CaseResult{{
			JobID: submission.Data.CurrentRevision.JobID, RunID: submission.Data.CurrentRevision.RunID,
			CaseID: testdata.Groups[0].Cases[0].ID.String(), CaseNo: 1,
			Status: "done", Verdict: "Accepted", Score: 100,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodGet, "/domains/"+team.ID.String()+"/contests/"+contest.ID.String()+"/scoreboard", nil)
	request.Header.Set("Authorization", "Bearer "+contenderToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("scoreboard: %d %s", record.Code, record.Body.String())
	}
	var board struct {
		Data struct {
			Format string `json:"format"`
			Freeze struct {
				IsFrozen bool `json:"isFrozen"`
			} `json:"freeze"`
			Entries []struct {
				Rank       int     `json:"rank"`
				TotalScore float64 `json:"totalScore"`
				Problems   []struct {
					Label    string  `json:"label"`
					Score    float64 `json:"score"`
					IsSolved bool    `json:"isSolved"`
				} `json:"problems"`
			} `json:"entries"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &board); err != nil {
		t.Fatal(err)
	}
	if board.Data.Format != "fully_open" || len(board.Data.Entries) != 1 {
		t.Fatalf("unexpected board shape: %s", record.Body.String())
	}
	entry := board.Data.Entries[0]
	if entry.Rank != 1 || entry.TotalScore != 100 || entry.Problems[0].Score != 100 || !entry.Problems[0].IsSolved {
		t.Fatalf("scoreboard totals: %s", record.Body.String())
	}

	// After the contest ends the temporary privilege evaporates: the private
	// problem is no longer readable or submittable outside the contest.
	if s.domainService.ContestProblemBypass(mustUUID(contenderID), "contest-secret", now.Add(2*time.Hour)) {
		t.Fatal("temporary privilege must expire after the contest ends")
	}
	if _, err := s.problemService.Problem(mustUUID(contenderID), "contest-secret"); err == nil {
		t.Fatal("private problem must not be readable after the contest")
	}
}

func TestContestSubmissionCapRoute(t *testing.T) {
	s, ownerID := domainTestServer(t)
	contestProblemFixture(t, s, ownerID, "capped-task", problem.VisibilityPublic)
	team, err := s.domainService.CreateTeam(mustUUID(ownerID), domain.TeamInput{Name: "Cap Team", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	contest, err := s.domainService.CreateContest(mustUUID(ownerID), domain.ContestInput{
		DomainID: team.ID, Name: "NOI Style", StartsAt: now.Add(-time.Minute), EndsAt: now.Add(time.Hour),
		Format: domain.FormatNOI, MaxSubmissionsPerProblem: 1,
		Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: "capped-task", Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	userID, token := registerDomainUser(t, s, "capped@example.com")
	if _, err := s.domainService.JoinByUUID(mustUUID(userID), team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.domainService.Register(mustUUID(userID), contest.ID, ""); err != nil {
		t.Fatal(err)
	}
	submit := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/contests/"+contest.ID.String()+"/submit",
			strings.NewReader(`{"problemLabel":"A","language":"python3","source":"print(2)"}`))
		request.Header.Set("Authorization", "Bearer "+token)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		return record
	}
	if record := submit(); record.Code != http.StatusAccepted {
		t.Fatalf("first capped submit: %d %s", record.Code, record.Body.String())
	}
	if record := submit(); record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "submission_limit_exceeded") {
		t.Fatalf("capped second submit: %d %s", record.Code, record.Body.String())
	}
}

func TestContestRoutesFailClosedOnCaptcha(t *testing.T) {
	s := New(config.Config{
		AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour,
		JWTAccessSecret: "a", JWTRefreshSecret: "r",
		RecaptchaEnabled: true, RecaptchaSecretKey: "secret",
		RecaptchaVerifyURL: "http://127.0.0.1:1/unused",
	})
	_, token, err := s.auth.Register("captcha@example.com", "password1234", "Captcha")
	if err != nil {
		t.Fatal(err)
	}
	endpoints := []struct {
		method, path string
		body         string
		code         string
	}{
		{http.MethodPost, "/contests/00000000-0000-0000-0000-000000000000/submit", `{}`, "recaptcha_required"},
		{http.MethodPost, "/teams/join-by-uuid", `{"uuid":"00000000-0000-0000-0000-000000000000"}`, "recaptcha_required"},
		{http.MethodPost, "/domains/0/admin/users/batch-permissions", `{"scope":"domain","reason":"x","updates":[{"userId":"00000000-0000-0000-0000-000000000000","deny":["blog.create"]}]}`, "recaptcha_required"},
	}
	for _, endpoint := range endpoints {
		request := httptest.NewRequest(endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
		request.Header.Set("Authorization", "Bearer "+token)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), endpoint.code) {
			t.Fatalf("%s %s captcha fail-closed: %d %s", endpoint.method, endpoint.path, record.Code, record.Body.String())
		}
	}
	// Read-only scoreboard calls stay captcha-free.
	request := httptest.NewRequest(http.MethodGet, "/domains/0/contests/00000000-0000-0000-0000-000000000000/scoreboard", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code == http.StatusForbidden && strings.Contains(record.Body.String(), "recaptcha") {
		t.Fatalf("read-only scoreboard must not require captcha: %d %s", record.Code, record.Body.String())
	}
}

func loginDomainUser(t *testing.T, s *Server, email string) string {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/auth/login",
		strings.NewReader(`{"email":"`+email+`","password":"password1234"}`))
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("login %s: %d %s", email, record.Code, record.Body.String())
	}
	var response struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil || response.Data.AccessToken == "" {
		t.Fatalf("login token: %s (%v)", record.Body.String(), err)
	}
	return response.Data.AccessToken
}
