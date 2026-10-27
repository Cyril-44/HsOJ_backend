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

func mustCreateProblem(t *testing.T, s *Server, owner uuid.UUID, slug string, domainID uuid.UUID, visibility bool, _ bool) string {
	t.Helper()
	created, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		Slug: slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: slug}}, TypeCode: "traditional",
		Languages: append(problem.DefaultProblemLanguages(), problem.ProblemLanguage{Language: "python", Version: "3"}),
		Grants:    testProblemGrants(visibility, domainID), TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, owner, slug, created.CurrentRevision.ID, "publish fixture"); err != nil {
		t.Fatal(err)
	}
	return slug
}

func TestContestListOwnerAndParticipantFilters(t *testing.T) {
	s := fixServer(t)
	ownerID, _ := fixUser(t, s, "cf-owner@hsoj.local")
	peerID, peerToken := fixUser(t, s, "cf-peer@hsoj.local")
	_, otherToken := fixUser(t, s, "cf-other@hsoj.local")

	mustCreateProblem(t, s, ownerID, "cf-task", uuid.Nil, true, false)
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
