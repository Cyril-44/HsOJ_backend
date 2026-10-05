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

// Acceptance suite for the team/contest designed API batch.

// Acceptance 1: scope filtering and viewer-computed fields on GET /teams.
func TestTeamListScopeAndViewerFields(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "scope-owner@hsoj.local")
	memberID, memberToken := fixUser(t, s, "scope-member@hsoj.local")
	_, outsiderToken := fixUser(t, s, "scope-outsider@hsoj.local")

	owned, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "Alpha Owned", JoinType: domain.JoinOpen, IsPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.domainService.CreateTeam(memberID, domain.TeamInput{Name: "Beta Other", JoinType: domain.JoinOpen, IsPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	private, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "Gamma Private", JoinType: domain.JoinClosed, IsPublic: false})
	if err != nil {
		t.Fatal(err)
	}

	listIDs := func(token, scope, q string) (ids []string, body string) {
		request := httptest.NewRequest(http.MethodGet, "/teams?scope="+scope+"&q="+q, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusOK {
			t.Fatalf("list teams scope=%s q=%s: %d %s", scope, q, record.Code, record.Body.String())
		}
		var response struct {
			Data struct {
				Items []struct {
					ID          string `json:"id"`
					Name        string `json:"name"`
					MemberCount int    `json:"memberCount"`
					IsMember    bool   `json:"isMember"`
					IsOwner     bool   `json:"isOwner"`
				} `json:"items"`
			} `json:"data"`
		}
		if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		for _, item := range response.Data.Items {
			ids = append(ids, item.ID)
		}
		return ids, record.Body.String()
	}

	// scope=owned: only teams the caller owns (including private ones).
	ids, _ := listIDs(ownerToken, "owned", "")
	if len(ids) != 2 || !contains(ids, owned.ID.String()) || !contains(ids, private.ID.String()) {
		t.Fatalf("scope=owned must return only owned teams: %v", ids)
	}
	ids, _ = listIDs(memberToken, "owned", "")
	if len(ids) != 1 || !contains(ids, other.ID.String()) {
		t.Fatalf("scope=owned for the other owner: %v", ids)
	}
	// scope=joined: only memberships.
	ids, _ = listIDs(memberToken, "joined", "")
	if len(ids) != 1 || !contains(ids, other.ID.String()) {
		t.Fatalf("scope=joined must return only member teams: %v", ids)
	}
	// scope=all for a member shows their private team but not others'.
	ids, _ = listIDs(memberToken, "all", "")
	if !contains(ids, other.ID.String()) || contains(ids, private.ID.String()) {
		t.Fatalf("scope=all visibility broken: %v", ids)
	}
	// q narrows by name substring.
	ids, _ = listIDs(ownerToken, "owned", "beta")
	if len(ids) != 0 {
		t.Fatalf("q filter must exclude non-matching names: %v", ids)
	}
	ids, body := listIDs(ownerToken, "owned", "gamma")
	if len(ids) != 1 || !contains(ids, private.ID.String()) {
		t.Fatalf("q filter must find Gamma Private: %v", ids)
	}
	// Viewer flags: owner sees isOwner+isMember, member of other sees neither
	// for it, and memberCount counts members (owner only → 1).
	if !strings.Contains(body, `"isOwner":true`) || !strings.Contains(body, `"memberCount":1`) {
		t.Fatalf("viewer flags missing: %s", body)
	}
	_, outsiderBody := listIDs(outsiderToken, "all", "")
	if !strings.Contains(outsiderBody, `"isMember":false`) || !strings.Contains(outsiderBody, `"isOwner":false`) {
		t.Fatalf("outsider flags missing: %s", outsiderBody)
	}
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

// Acceptance 2 + member/blacklist lifecycle (acceptance 3).
func TestTeamProfilePatchAndMemberBlacklistLifecycle(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "profile-owner@hsoj.local")
	memberID, memberToken := fixUser(t, s, "profile-member@hsoj.local")
	adminID, adminToken := fixUser(t, s, "profile-admin@hsoj.local")

	team, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "Patchable", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	for pair, role := range map[uuid.UUID]domain.Role{
		memberID: domain.RoleMember, adminID: domain.RoleAdmin,
	} {
		if err := s.domainService.ChangeMemberRole(ownerID, team.ID, pair, role); err != nil {
			t.Fatal(err)
		}
	}
	// The member joins the open team as a plain member.
	if _, err := s.domainService.JoinByUUID(memberID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	// Owner patches signature + icon.
	record := doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String(), ownerToken,
		`{"description":"ICPC 集训队","iconUrl":"https://cdn.example.org/icon.png","reason":"refresh"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("owner patch: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/domains/"+team.ID.String(), memberToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "ICPC 集训队") ||
		!strings.Contains(record.Body.String(), "https://cdn.example.org/icon.png") {
		t.Fatalf("profile not persisted: %s", record.Body.String())
	}
	// Plain members cannot patch anything.
	record = doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String(), memberToken, `{"name":"Hijack"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("member patch must 403: %d", record.Code)
	}
	// Admins may flip the join policy but not the profile.
	record = doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String(), adminToken, `{"joinType":"invite"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"joinType":"invite"`) {
		t.Fatalf("admin join policy: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String(), adminToken, `{"name":"Nope"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("admin profile patch must 403: %d", record.Code)
	}
	// Invalid icon URLs are rejected.
	record = doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String(), ownerToken, `{"iconUrl":"ftp://bad"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("invalid icon must 400: %d", record.Code)
	}

	// Member removal: admin removes the plain member with alsoBlacklist.
	record = doJSON(t, s, http.MethodDelete, "/teams/"+team.ID.String()+"/members/"+memberID.String(), adminToken,
		`{"reason":"灌水","alsoBlacklist":true}`)
	if record.Code != http.StatusOK {
		t.Fatalf("remove member: %d %s", record.Code, record.Body.String())
	}
	if s.domainService.IsMember(team.ID, memberID) {
		t.Fatal("member must be removed")
	}
	// Blacklisted → join-by-uuid permanently 403.
	record = doJSON(t, s, http.MethodPost, "/teams/join-by-uuid", memberToken, `{"uuid":"`+team.ID.String()+`"}`)
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "domain_blacklisted") {
		t.Fatalf("blacklisted join: %d %s", record.Code, record.Body.String())
	}
	// Blacklist listing: admins only.
	record = doJSON(t, s, http.MethodGet, "/teams/"+team.ID.String()+"/blacklist", adminToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), memberID.String()) ||
		!strings.Contains(record.Body.String(), "灌水") {
		t.Fatalf("blacklist list: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/teams/"+team.ID.String()+"/blacklist", memberToken, "")
	if record.Code != http.StatusForbidden {
		t.Fatalf("outsider blacklist list: %d", record.Code)
	}
	// Owner cannot be removed.
	record = doJSON(t, s, http.MethodDelete, "/teams/"+team.ID.String()+"/members/"+ownerID.String(), adminToken,
		`{"reason":"coup"}`)
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "owner_immovable") {
		t.Fatalf("owner removal: %d %s", record.Code, record.Body.String())
	}
	// Admin cannot remove another admin (same rank).
	peerAdminID, _ := fixUser(t, s, "profile-admin2@hsoj.local")
	if err := s.domainService.ChangeMemberRole(ownerID, team.ID, peerAdminID, domain.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	record = doJSON(t, s, http.MethodDelete, "/teams/"+team.ID.String()+"/members/"+peerAdminID.String(), adminToken,
		`{"reason":"rival"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("admin vs admin removal must 403: %d", record.Code)
	}
	// Un-blacklist re-allows joining.
	record = doJSON(t, s, http.MethodDelete, "/teams/"+team.ID.String()+"/blacklist/"+memberID.String(), ownerToken,
		`{"reason":"appeal accepted"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("un-blacklist: %d %s", record.Code, record.Body.String())
	}
	// Un-blacklisted, the user may join again; the team is invite-only now,
	// so the join lands as a pending request instead of a 403.
	record = doJSON(t, s, http.MethodPost, "/teams/join-by-uuid", memberToken, `{"uuid":"`+team.ID.String()+`"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"status":"pending"`) {
		t.Fatalf("re-join after un-blacklist (invite policy now): %d %s", record.Code, record.Body.String())
	}
}

// Acceptance 4: contest register/withdraw drives submit permission.
func TestContestRegisterFlow(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "reg-owner@hsoj.local")
	contenderID, contenderToken := fixUser(t, s, "reg-contender@hsoj.local")
	contestProblemFixture(t, s, ownerID.String(), "register-task", problem.VisibilityPublic)

	team, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "RegTeam", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.domainService.JoinByUUID(contenderID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	contest, err := s.domainService.CreateContest(ownerID, domain.ContestInput{
		DomainID: team.ID, Name: "Register Cup", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format: domain.FormatFullyOpen, Participation: domain.ParticipationDomainMembers,
		Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: "register-task", Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}

	submit := func() int {
		record := doJSON(t, s, http.MethodPost, "/contests/"+contest.ID.String()+"/submit", contenderToken,
			`{"problemLabel":"A","language":"python/3","source":"print(2)"}`)
		return record.Code
	}

	// Unregistered submit on a non-open format: 409 not_registered.
	if code := submit(); code != http.StatusConflict {
		t.Fatalf("unregistered submit: %d", code)
	}
	// Register → 200 {registered:true}; duplicate → 409.
	record := doJSON(t, s, http.MethodPost, "/contests/"+contest.ID.String()+"/register", contenderToken, `{"reason":"报名"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"registered":true`) {
		t.Fatalf("register: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodPost, "/contests/"+contest.ID.String()+"/register", contenderToken, `{"reason":"again"}`)
	if record.Code != http.StatusConflict || !strings.Contains(record.Body.String(), "already_registered") {
		t.Fatalf("duplicate register: %d %s", record.Code, record.Body.String())
	}
	// Registered → submit passes the registration gate.
	if code := submit(); code == http.StatusConflict {
		t.Fatalf("registered submit must pass the gate, got %d", code)
	}
	// Withdraw → submit conflicts again; double withdraw → 409.
	record = doJSON(t, s, http.MethodPost, "/contests/"+contest.ID.String()+"/register", contenderToken,
		`{"withdrawn":true,"reason":"有事"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"registered":false`) {
		t.Fatalf("withdraw: %d %s", record.Code, record.Body.String())
	}
	if code := submit(); code != http.StatusConflict {
		t.Fatalf("post-withdraw submit: %d", code)
	}
	record = doJSON(t, s, http.MethodPost, "/contests/"+contest.ID.String()+"/register", contenderToken,
		`{"withdrawn":true,"reason":"again"}`)
	if record.Code != http.StatusConflict {
		t.Fatalf("double withdraw: %d", record.Code)
	}
	// Reason is required by the contract.
	record = doJSON(t, s, http.MethodPost, "/contests/"+contest.ID.String()+"/register", contenderToken, `{}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("register without reason: %d", record.Code)
	}

	// Open contests auto-register on first submit and invite contests admit
	// only managers/domain admins.
	openContest, err := s.domainService.CreateContest(ownerID, domain.ContestInput{
		DomainID: team.ID, Name: "Open Cup", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format: domain.FormatFullyOpen, Participation: domain.ParticipationOpen,
		Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: "register-task", Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	record = doJSON(t, s, http.MethodPost, "/contests/"+openContest.ID.String()+"/submit", contenderToken,
		`{"problemLabel":"A","language":"python/3","source":"print(2)"}`)
	if record.Code != http.StatusAccepted {
		t.Fatalf("open contest auto-register submit: %d %s", record.Code, record.Body.String())
	}
	if _, registered := s.domainService.ParticipantRole(openContest.ID, contenderID); !registered {
		t.Fatal("open contest must auto-register on first submit")
	}
	inviteContest, err := s.domainService.CreateContest(ownerID, domain.ContestInput{
		DomainID: team.ID, Name: "Invite Cup", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format: domain.FormatFullyOpen, Participation: domain.ParticipationInvite,
		Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: "register-task", Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	record = doJSON(t, s, http.MethodPost, "/contests/"+inviteContest.ID.String()+"/register", contenderToken, `{"reason":"想参加"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("invite contest registration for a member: %d", record.Code)
	}
	// The creator is already registered as the contest manager.
	record = doJSON(t, s, http.MethodPost, "/contests/"+inviteContest.ID.String()+"/register", ownerToken, `{"reason":"organizer"}`)
	if record.Code != http.StatusConflict || !strings.Contains(record.Body.String(), "already_registered") {
		t.Fatalf("creator re-registration on an invite contest: %d %s", record.Code, record.Body.String())
	}
	// A domain admin may register for an invite contest.
	adminID, adminToken := fixUser(t, s, "reg-admin@hsoj.local")
	if err := s.domainService.ChangeMemberRole(ownerID, team.ID, adminID, domain.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	record = doJSON(t, s, http.MethodPost, "/contests/"+inviteContest.ID.String()+"/register", adminToken, `{"reason":"staff"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"registered":true`) {
		t.Fatalf("invite contest registration for a domain admin: %d %s", record.Code, record.Body.String())
	}
}
