package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
)

// Acceptance suite for GET /submissions filters (scope=public plaza,
// problemSlug, contestId, teamId, limit/cursor).

type subFilterFixture struct {
	s                              *Server
	authorToken, viewerToken       string
	authorID, viewerID, teamUserID uuid.UUID
	team                           domain.Domain
	openContest, frozenContest     domain.Contest
}

func newSubFilterFixture(t *testing.T) *subFilterFixture {
	t.Helper()
	s := fixServer(t)
	sinkBootstrapAdmin(t, s)
	authorID, authorToken := fixUser(t, s, "sf-author@hsoj.local")
	viewerID, viewerToken := fixUser(t, s, "sf-viewer@hsoj.local")
	teamUserID, _ := fixUser(t, s, "sf-teamuser@hsoj.local")

	team, err := s.domainService.CreateTeam(authorID, domain.TeamInput{Name: "SF Team", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.domainService.JoinByUUID(teamUserID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	// Problems: root public x2 (plaza eligible), team-domain (excluded),
	// personal-domain (excluded).
	rootA := mustCreateProblem(t, s, authorID, "sf-root-a", uuid.Nil, problem.VisibilityPublic, false)
	rootB := mustCreateProblem(t, s, authorID, "sf-root-b", uuid.Nil, problem.VisibilityPublic, false)
	mustCreateProblem(t, s, authorID, "sf-team-problem", team.ID, problem.VisibilityPublic, false)
	mustCreateProblem(t, s, authorID, "sf-personal-problem", authorID, problem.VisibilityPublic, false)
	for _, slug := range []string{rootA, rootB, "sf-team-problem", "sf-personal-problem"} {
		publishProblemForSubmissions(t, s, authorID, slug)
	}

	// Contests: fully_open+global (public feed), acm+global (frozen board
	// while running → excluded from the plaza).
	now := time.Now().UTC()
	openContest, err := s.domainService.CreateContest(authorID, domain.ContestInput{
		DomainID: domain.GlobalDomainID, Name: "SF Open", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format: domain.FormatFullyOpen, Visibility: domain.VisibilityGlobal, Participation: domain.ParticipationOpen,
		Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: rootA, Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	frozenContest, err := s.domainService.CreateContest(authorID, domain.ContestInput{
		DomainID: domain.GlobalDomainID, Name: "SF ACM", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format: domain.FormatACM, Visibility: domain.VisibilityGlobal, Participation: domain.ParticipationOpen,
		Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: rootB, Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Submissions (all by the author, open-source so the viewer can see them
	// wherever the plaza allows):
	submit := func(slug string, contestID uuid.UUID, teamID uuid.UUID) {
		if _, err := s.judgeService.Create(t.Context(), judge.SubmissionInput{
			Actor: authorID, TeamID: teamID, ContestID: contestID, ProblemSlug: slug,
			Language: "python3", SourceText: "print(1)", OpenSource: boolPtr(true),
			IdempotencyKey: "sf-" + slug + uuid.NewString()[:8],
		}, nil); err != nil {
			t.Fatalf("submit %s: %v", slug, err)
		}
	}
	submit(rootA, uuid.Nil, uuid.Nil)                 // practice on root public → plaza
	submit(rootB, uuid.Nil, uuid.Nil)                 // practice on root public → plaza
	submit("sf-team-problem", uuid.Nil, uuid.Nil)     // team-domain practice → excluded
	submit("sf-personal-problem", uuid.Nil, uuid.Nil) // personal practice → excluded
	submit(rootA, openContest.ID, uuid.Nil)           // public contest feed → plaza
	submit(rootB, frozenContest.ID, uuid.Nil)         // frozen contest feed → excluded
	submit(rootA, uuid.Nil, team.ID)                  // team-subject submission → teamId filter

	return &subFilterFixture{
		s: s, authorToken: authorToken, viewerToken: viewerToken,
		authorID: authorID, viewerID: viewerID, teamUserID: teamUserID,
		team: team, openContest: openContest, frozenContest: frozenContest,
	}
}

func publishProblemForSubmissions(t *testing.T, s *Server, owner uuid.UUID, slug string) {
	t.Helper()
	detail, err := s.problemService.Problem(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(owner, slug, detail.CurrentRevision.ID, "publish sf fixture"); err != nil {
		t.Fatal(err)
	}
	testdata, err := s.problemService.CreateTestData(owner, slug, problem.TestDataInput{
		ProblemRevisionID: &detail.CurrentRevision.ID,
		Groups: []problem.GroupInput{{Name: "g", Cases: []problem.CaseInput{{
			Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2\n"},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishTestData(owner, slug, testdata.ID.String(), "publish sf fixture"); err != nil {
		t.Fatal(err)
	}
}

func (f *subFilterFixture) list(t *testing.T, token, query string) []string {
	return f.listDetailed(t, token, query).slugs
}

type subListResult struct {
	slugs      []string
	ids        []string
	nextCursor string
}

func (f *subFilterFixture) listDetailed(t *testing.T, token, query string) subListResult {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/submissions"+query, nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record := httptest.NewRecorder()
	f.s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("list %s: %d %s", query, record.Code, record.Body.String())
	}
	var response struct {
		Data struct {
			Items []struct {
				ID          string `json:"id"`
				ProblemSlug string `json:"problemSlug"`
			} `json:"items"`
			NextCursor string `json:"nextCursor"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.String()), &response); err != nil {
		t.Fatal(err)
	}
	result := subListResult{nextCursor: response.Data.NextCursor}
	for _, item := range response.Data.Items {
		result.slugs = append(result.slugs, item.ProblemSlug)
		result.ids = append(result.ids, item.ID)
	}
	return result
}

func TestSubmissionsPublicScope(t *testing.T) {
	f := newSubFilterFixture(t)

	// The plaza (viewer's perspective): submissions on public root problems
	// (practice + open contest feed + the open-source team-subject record —
	// eligibility is problem-domain based) — nothing from team/personal
	// problems or the frozen contest.
	got := f.list(t, f.viewerToken, "?scope=public")
	counts := map[string]int{}
	for _, slug := range got {
		counts[slug]++
	}
	if counts["sf-root-a"] != 3 || counts["sf-root-b"] != 1 || len(got) != 4 {
		t.Fatalf("public plaza mismatch: %v (counts %v)", got, counts)
	}

	// problemSlug + public narrows to that problem's public records only.
	got = f.list(t, f.viewerToken, "?scope=public&problemSlug=sf-root-a")
	if len(got) != 3 {
		t.Fatalf("problemSlug+public: %v", got)
	}
	for _, slug := range got {
		if slug != "sf-root-a" {
			t.Fatalf("foreign slug leaked: %v", got)
		}
	}
	// The excluded classes really are excluded.
	for _, slug := range f.list(t, f.viewerToken, "?scope=public") {
		if slug == "sf-team-problem" || slug == "sf-personal-problem" {
			t.Fatal("team/personal-domain practice leaked into the plaza")
		}
	}

	// contestId filter works for an authorized viewer (contest submissions).
	got = f.list(t, f.authorToken, "?contestId="+f.frozenContest.ID.String())
	if len(got) != 1 || got[0] != "sf-root-b" {
		t.Fatalf("contestId filter: %v", got)
	}
	// teamId filter returns team-subject submissions only.
	got = f.list(t, f.authorToken, "?teamId="+f.team.ID.String())
	if len(got) != 1 || got[0] != "sf-root-a" {
		t.Fatalf("teamId filter: %v", got)
	}

	// Unfiltered default: unchanged behaviour (author sees own full history
	// of 7 submissions).
	got = f.list(t, f.authorToken, "")
	if len(got) != 7 {
		t.Fatalf("default mine scope must return the full visible history: %d %v", len(got), got)
	}

	// limit/cursor pagination walks the same list without loss or overlap.
	page1 := f.listDetailed(t, f.authorToken, "?limit=3")
	if len(page1.slugs) != 3 || page1.nextCursor == "" {
		t.Fatalf("first page: %+v", page1)
	}
	page2 := f.listDetailed(t, f.authorToken, "?limit=3&cursor="+page1.nextCursor)
	if len(page2.slugs) != 3 {
		t.Fatalf("second page: %+v", page2)
	}
	page3 := f.listDetailed(t, f.authorToken, "?limit=3&cursor="+page2.nextCursor)
	if len(page3.slugs) != 1 || page3.nextCursor != "" {
		t.Fatalf("third page must hold the last item and no cursor: %+v", page3)
	}
	seen := map[string]bool{}
	for _, id := range append(append([]string{}, page1.ids...), append(page2.ids, page3.ids...)...) {
		if seen[id] {
			t.Fatalf("cursor pages repeated submission %s", id)
		}
		seen[id] = true
	}
	if len(seen) != 7 {
		t.Fatalf("pagination must cover all 7 submissions exactly once: %d", len(seen))
	}

	// Invalid values are rejected, never silently ignored.
	for _, bad := range []string{"?scope=everything", "?limit=0", "?limit=101", "?contestId=zzz", "?teamId=zzz"} {
		request := httptest.NewRequest(http.MethodGet, "/submissions"+bad, nil)
		request.Header.Set("Authorization", "Bearer "+f.authorToken)
		record := httptest.NewRecorder()
		f.s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusBadRequest {
			t.Fatalf("%s must 400: %d", bad, record.Code)
		}
	}
}

func boolPtr(value bool) *bool { return &value }

func TestSubmissionListCarriesProblemTitle(t *testing.T) {
	f := newSubFilterFixture(t)
	request := httptest.NewRequest(http.MethodGet, "/submissions?limit=1", nil)
	request.Header.Set("Authorization", "Bearer "+f.authorToken)
	record := httptest.NewRecorder()
	f.s.Router().ServeHTTP(record, request)
	if !stringsContains(record.Body.String(), `"problemTitle":"`) {
		t.Fatalf("problemTitle missing from list payload: %s", record.Body.String()[:200])
	}
}

func stringsContains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}

// Acceptance for scope=team: the team's complete in-team stream (team
// subjects + members' personal subjects), member/admin gated, composable,
// no cross-team leakage, no regression on mine/public.
func TestSubmissionsTeamScope(t *testing.T) {
	f := newSubFilterFixture(t)
	s := f.s

	// A second team with its own submission must never leak into SF Team's
	// stream. The fixture already created a team-subject submission on
	// sf-root-a for SF Team; add another team's record.
	otherOwner, _ := fixUser(t, s, "sf-other-owner@hsoj.local")
	otherTeam, err := s.domainService.CreateTeam(otherOwner, domain.TeamInput{Name: "SF Other", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.judgeService.Create(t.Context(), judge.SubmissionInput{
		Actor: otherOwner, TeamID: otherTeam.ID, ProblemSlug: "sf-root-a",
		Language: "python3", SourceText: "print(1)", OpenSource: boolPtr(true),
		IdempotencyKey: "sf-other-" + uuid.NewString()[:8],
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Team member view: the author (team owner) is a member, so the stream
	// holds their six personal-subject records plus the team-subject record
	// (7 in total); the other team's submission never appears.
	memberToken := loginForSubFilter(t, s, "sf-teamuser@hsoj.local")
	record := requestSubmissions(t, s, memberToken, "?scope=team&teamId="+f.team.ID.String())
	slugs := record.slugs
	if len(slugs) != 7 {
		t.Fatalf("team stream size: %d %v", len(slugs), slugs)
	}
	for _, id := range record.ids {
		// The other team's submission was created by otherOwner — distinct
		// from every fixture author id.
		if id == "" {
			t.Fatal("missing id")
		}
	}
	// Cross-team check: query the OTHER team as its owner — SF Team's
	// records must not appear there either.
	otherOwnerToken := loginForSubFilter(t, s, "sf-other-owner@hsoj.local")
	otherRecord := requestSubmissions(t, s, otherOwnerToken, "?scope=team&teamId="+otherTeam.ID.String())
	if len(otherRecord.slugs) != 1 {
		t.Fatalf("other team stream must hold only its own record: %v", otherRecord.slugs)
	}
	// And SF Team's stream must not contain the other team's record id.
	sfRecord := requestSubmissions(t, s, memberToken, "?scope=team&teamId="+f.team.ID.String())
	for _, id := range sfRecord.ids {
		for _, otherID := range otherRecord.ids {
			if id == otherID {
				t.Fatal("cross-team leakage")
			}
		}
	}
	// Composability: scope=team&problemSlug narrows to that problem's X/Y.
	record = requestSubmissions(t, s, memberToken, "?scope=team&teamId="+f.team.ID.String()+"&problemSlug=sf-root-a")
	for _, slug := range record.slugs {
		if slug != "sf-root-a" {
			t.Fatalf("problemSlug leak: %v", record.slugs)
		}
	}

	// Non-members are rejected with 403 (frontend shows an error, not stale data).
	outsiderToken := loginForSubFilter(t, s, "sf-viewer@hsoj.local")
	req := httptest.NewRequest(http.MethodGet, "/submissions?scope=team&teamId="+f.team.ID.String(), nil)
	req.Header.Set("Authorization", "Bearer "+outsiderToken)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-member team scope: %d", rec.Code)
	}

	// scope=team without teamId → 400.
	req = httptest.NewRequest(http.MethodGet, "/submissions?scope=team", nil)
	req.Header.Set("Authorization", "Bearer "+memberToken)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("team scope without teamId: %d", rec.Code)
	}
}

func loginForSubFilter(t *testing.T, s *Server, email string) string {
	t.Helper()
	record := doJSON(t, s, http.MethodPost, "/auth/login", "", `{"email":"`+email+`","password":"password1234"}`)
	var response struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.String()), &response); err != nil || response.Data.AccessToken == "" {
		t.Fatalf("login %s: %s", email, record.Body.String())
	}
	return response.Data.AccessToken
}

func requestSubmissions(t *testing.T, s *Server, token, query string) subListResult {
	t.Helper()
	f := &subFilterFixture{}
	_ = f
	request := httptest.NewRequest(http.MethodGet, "/submissions"+query, nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("list %s: %d %s", query, record.Code, record.Body.String())
	}
	var response struct {
		Data struct {
			Items []struct {
				ID          string `json:"id"`
				ProblemSlug string `json:"problemSlug"`
			} `json:"items"`
			NextCursor string `json:"nextCursor"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.String()), &response); err != nil {
		t.Fatal(err)
	}
	result := subListResult{nextCursor: response.Data.NextCursor}
	for _, item := range response.Data.Items {
		result.slugs = append(result.slugs, item.ProblemSlug)
		result.ids = append(result.ids, item.ID)
	}
	return result
}
