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
	"hsoj/internal/problem"
)

// Acceptance suite for the list domain/owner/participant filters.

func TestProblemListDomainAndOwnerFilters(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "pf-owner@hsoj.local")
	memberID, memberToken := fixUser(t, s, "pf-member@hsoj.local")
	_, outsiderToken := fixUser(t, s, "pf-outsider@hsoj.local")
	adminID, _ := fixUser(t, s, "pf-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	team, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "PF Team", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.domainService.JoinByUUID(memberID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	// Root-domain public problem, a team-domain problem, an exposed
	// team-domain problem, another team's hidden problem, and a personal
	// (user-domain) problem.
	mustCreateProblem(t, s, ownerID, "pf-root", uuid.Nil, problem.VisibilityPublic, false)
	mustCreateProblem(t, s, ownerID, "pf-team", team.ID, problem.VisibilityPublic, false)
	exposed := mustCreateProblem(t, s, ownerID, "pf-team-exposed", team.ID, problem.VisibilityPublic, false)
	if _, err := s.problemService.SetGlobalExposure(adminID, "pf-team-exposed", true, "feature"); err != nil {
		t.Fatal(err)
	}
	otherTeam, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "PF Other", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	mustCreateProblem(t, s, ownerID, "pf-other-team", otherTeam.ID, problem.VisibilityPublic, false)
	mustCreateProblem(t, s, ownerID, "pf-personal", ownerID, problem.VisibilityPublic, false)

	slugs := func(token, query string) []string {
		request := httptest.NewRequest(http.MethodGet, "/problems"+query, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusOK {
			t.Fatalf("list %s: %d %s", query, record.Code, record.Body.String())
		}
		var response struct {
			Data struct {
				Items []struct {
					Slug string `json:"slug"`
				} `json:"items"`
			} `json:"data"`
		}
		if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(response.Data.Items))
		for _, item := range response.Data.Items {
			out = append(out, item.Slug)
		}
		return out
	}
	has := func(items []string, want ...string) bool {
		set := map[string]bool{}
		for _, item := range items {
			set[item] = true
		}
		for _, w := range want {
			if !set[w] {
				return false
			}
		}
		return true
	}
	only := func(items []string, want ...string) bool {
		return has(items, want...) && len(items) == len(want)
	}

	// Root scope: root-owned + exposed mirrors; other-domain and personal
	// problems stay out.
	root := slugs(memberToken, "?domainId=0")
	if !only(root, "pf-root", "pf-team-exposed") {
		t.Fatalf("root scope must list root-owned + exposed mirrors: %v", root)
	}
	// Team scope: only that team's home-owned problems (exposed included,
	// ownership unchanged).
	teamScope := slugs(memberToken, "?domainId="+team.ID.String())
	if !only(teamScope, "pf-team", "pf-team-exposed") {
		t.Fatalf("team scope leaked foreign problems: %v", teamScope)
	}
	// Personal scope: only the user's own domain problems.
	personal := slugs(ownerToken, "?domainId="+ownerID.String())
	if !only(personal, "pf-personal") {
		t.Fatalf("personal scope: %v", personal)
	}
	// ownerId filter stacks with the domain scope.
	owned := slugs(memberToken, "?domainId="+team.ID.String()+"&ownerId="+ownerID.String())
	if !only(owned, "pf-team", "pf-team-exposed") {
		t.Fatalf("owner filter: %v", owned)
	}
	// ownerId alone across domains — from the owner's own view (the
	// "my problems" tab) every fixture problem is visible.
	allOwned := slugs(ownerToken, "?ownerId="+ownerID.String())
	if len(allOwned) != 5 {
		t.Fatalf("owner-only filter must span domains: %v", allOwned)
	}
	// The same filter for an outsider only returns what visibility allows.
	outsiderOwned := slugs(outsiderToken, "?ownerId="+ownerID.String())
	if len(outsiderOwned) != 3 { // root + personal-public + exposed mirror
		t.Fatalf("owner filter must still respect visibility: %v", outsiderOwned)
	}
	// Visibility still applies inside a scope: for the outsider the team
	// scope yields only the exposed mirror — the domain-walled pf-team is
	// filtered out even though it is "public inside the domain".
	outsiderTeam := slugs(outsiderToken, "?domainId="+team.ID.String())
	if !only(outsiderTeam, "pf-team-exposed") {
		t.Fatalf("visibility must still gate the scope for outsiders: %v", outsiderTeam)
	}
	_ = exposed
	// Invalid values are rejected instead of ignored.
	request := httptest.NewRequest(http.MethodGet, "/problems?ownerId=not-a-uuid", nil)
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("invalid ownerId must 400: %d", record.Code)
	}
	// No params: unchanged behaviour — the member sees root + personal +
	// their own team's problems; the other team's wall still applies.
	plain := slugs(memberToken, "")
	if !has(plain, "pf-root", "pf-team", "pf-team-exposed", "pf-personal") || len(plain) != 4 {
		t.Fatalf("unfiltered list must include everything visible: %v", plain)
	}
}

func mustCreateProblem(t *testing.T, s *Server, owner uuid.UUID, slug string, domainID uuid.UUID, visibility problem.Visibility, _ bool) string {
	t.Helper()
	created, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		DomainID: domainID, Slug: slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: slug}}, TypeCode: "traditional",
		Languages:  append(problem.DefaultProblemLanguages(), problem.ProblemLanguage{Language: "python", Version: "3"}),
		Visibility: visibility, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(owner, slug, created.CurrentRevision.ID, "publish fixture"); err != nil {
		t.Fatal(err)
	}
	return slug
}

func TestContestListOwnerAndParticipantFilters(t *testing.T) {
	s := fixServer(t)
	ownerID, _ := fixUser(t, s, "cf-owner@hsoj.local")
	peerID, peerToken := fixUser(t, s, "cf-peer@hsoj.local")
	_, otherToken := fixUser(t, s, "cf-other@hsoj.local")

	mustCreateProblem(t, s, ownerID, "cf-task", uuid.Nil, problem.VisibilityPublic, false)
	now := time.Now().UTC()
	newContest := func(name string, creator uuid.UUID) domain.Contest {
		input := domain.ContestInput{
			DomainID: domain.GlobalDomainID, Name: name, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
			Format: domain.FormatFullyOpen, Participation: domain.ParticipationOpen,
			Visibility: domain.VisibilityDomain,
			Problems:   []domain.ContestProblem{{Label: "A", ProblemSlug: "cf-task", Points: 100}},
		}
		if name == "CF Mine" {
			input.Visibility = domain.VisibilityGlobal
		}
		contest, err := s.domainService.CreateContest(creator, input)
		if err != nil {
			t.Fatal(err)
		}
		return contest
	}
	mine := newContest("CF Mine", ownerID)
	theirs := newContest("CF Theirs", peerID)
	if err := s.domainService.Register(peerID, mine.ID, ""); err != nil {
		t.Fatal(err)
	}

	ids := func(token, query string) []string {
		request := httptest.NewRequest(http.MethodGet, "/contests"+query, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusOK {
			t.Fatalf("list %s: %d %s", query, record.Code, record.Body.String())
		}
		var response struct {
			Data struct {
				Items []struct {
					ID string `json:"id"`
				} `json:"items"`
			} `json:"data"`
		}
		if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(response.Data.Items))
		for _, item := range response.Data.Items {
			out = append(out, item.ID)
		}
		return out
	}
	only := func(items []string, want ...string) bool {
		set := map[string]bool{}
		for _, item := range items {
			set[item] = true
		}
		if len(set) != len(want) {
			return false
		}
		for _, w := range want {
			if !set[w] {
				return false
			}
		}
		return true
	}

	// ownerId: contests createdBy that user.
	owned := ids(otherToken, "?ownerId="+ownerID.String())
	if !only(owned, mine.ID.String()) {
		t.Fatalf("owner filter: %v", owned)
	}
	// participantId: contests the user registered for.
	participating := ids(peerToken, "?participantId="+peerID.String())
	if !only(participating, mine.ID.String(), theirs.ID.String()) {
		t.Fatalf("participant filter (creator auto-registers as manager): %v", participating)
	}
	// Combined: another viewer asks for the peer's registrations.
	peerFromOther := ids(otherToken, "?participantId="+peerID.String())
	if !only(peerFromOther, mine.ID.String()) {
		t.Fatalf("participant filter from another viewer (visibility applies): %v", peerFromOther)
	}
	// Invalid values 400, never silently ignored.
	request := httptest.NewRequest(http.MethodGet, "/contests?participantId=zzz", nil)
	request.Header.Set("Authorization", "Bearer "+peerToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusBadRequest || !strings.Contains(record.Body.String(), "invalid participantId") {
		t.Fatalf("invalid participantId must 400: %d %s", record.Code, record.Body.String())
	}
	// No params: unchanged behaviour (each viewer sees what it could before).
	plainOther := ids(otherToken, "")
	if !only(plainOther, mine.ID.String()) {
		t.Fatalf("unfiltered list for another viewer: %v", plainOther)
	}
	plainPeer := ids(peerToken, "")
	if !only(plainPeer, mine.ID.String(), theirs.ID.String()) {
		t.Fatalf("unfiltered list for the peer: %v", plainPeer)
	}
}
