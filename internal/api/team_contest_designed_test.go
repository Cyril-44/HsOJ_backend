package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	teamdomain "hsoj/internal/team"
)

// Acceptance suite for the team/contest designed API batch.

// Acceptance 1: scope filtering and viewer-computed fields on GET /teams.
func TestTeamListScopeAndViewerFields(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "scope-owner@hsoj.local")
	memberID, memberToken := fixUser(t, s, "scope-member@hsoj.local")
	_, outsiderToken := fixUser(t, s, "scope-outsider@hsoj.local")

	owned, err := s.teamService.CreateTeam(ownerID, teamdomain.TeamInput{Name: "Alpha Owned", JoinType: teamdomain.JoinOpen, IsPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.teamService.CreateTeam(memberID, teamdomain.TeamInput{Name: "Beta Other", JoinType: teamdomain.JoinOpen, IsPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	private, err := s.teamService.CreateTeam(ownerID, teamdomain.TeamInput{Name: "Gamma Private", JoinType: teamdomain.JoinClosed, IsPublic: false})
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

	team, err := s.teamService.CreateTeam(ownerID, teamdomain.TeamInput{Name: "Patchable", JoinType: teamdomain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	for pair, role := range map[uuid.UUID]teamdomain.Role{
		memberID: teamdomain.RoleMember, adminID: teamdomain.RoleAdmin,
	} {
		if err := s.teamService.ChangeMemberRole(ownerID, team.ID, pair, role); err != nil {
			t.Fatal(err)
		}
	}
	// The member joins the open team as a plain member.
	if _, err := s.teamService.JoinByUUID(memberID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	// Owner patches signature + icon.
	record := doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String()+"/profile", ownerToken,
		`{"description":"ICPC 集训队","iconUrl":"https://cdn.example.org/icon.png","reason":"refresh"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("owner patch: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/teams/"+team.ID.String(), memberToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "ICPC 集训队") ||
		!strings.Contains(record.Body.String(), "https://cdn.example.org/icon.png") {
		t.Fatalf("profile not persisted: %s", record.Body.String())
	}
	// Plain members cannot patch anything.
	record = doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String()+"/profile", memberToken, `{"name":"Hijack","reason":"unauthorized"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("member patch must 403: %d", record.Code)
	}
	// Admins may flip the join policy but not the profile.
	record = doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String(), adminToken, `{"joinType":"invite"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"joinType":"invite"`) {
		t.Fatalf("admin join policy: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String()+"/profile", adminToken, `{"name":"Nope","reason":"unauthorized"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("admin profile patch must 403: %d", record.Code)
	}
	// Invalid icon URLs are rejected.
	record = doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String()+"/profile", ownerToken, `{"iconUrl":"ftp://bad","reason":"invalid icon"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("invalid icon must 400: %d", record.Code)
	}

	// Member removal: admin removes the plain member with alsoBlacklist.
	record = doJSON(t, s, http.MethodDelete, "/teams/"+team.ID.String()+"/members/"+memberID.String(), adminToken,
		`{"reason":"灌水","alsoBlacklist":true}`)
	if record.Code != http.StatusOK {
		t.Fatalf("remove member: %d %s", record.Code, record.Body.String())
	}
	if s.teamService.IsMember(team.ID, memberID) {
		t.Fatal("member must be removed")
	}
	// Blacklisted → join-by-uuid permanently 403.
	record = doJSON(t, s, http.MethodPost, "/teams/join-by-uuid", memberToken, `{"uuid":"`+team.ID.String()+`"}`)
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "team_blacklisted") {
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
	if err := s.teamService.ChangeMemberRole(ownerID, team.ID, peerAdminID, teamdomain.RoleAdmin); err != nil {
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

// Attendance is recorded separately from versioned access grants.
func TestContestRegisterFlow(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "reg-owner@hsoj.local")
	member, memberToken := fixUser(t, s, "reg-member@hsoj.local")
	outsider, outsiderToken := fixUser(t, s, "reg-outsider@hsoj.local")
	contestProblemFixture(t, s, owner.String(), "register-task", true)
	team, err := s.teamService.CreateTeam(owner, teamdomain.TeamInput{Name: "Registration", JoinType: teamdomain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.teamService.JoinByUUID(member, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	c, err := s.teamService.CreateContest(owner, teamdomain.ContestInput{TeamID: team.ID, Name: "ACL Cup", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: teamdomain.FormatCSP, Problems: []teamdomain.ContestProblem{{Label: "A", ProblemSlug: "register-task", Points: 100}}})
	if err != nil {
		t.Fatal(err)
	}
	path := "/contests/" + c.ID.String()
	participantDetail := doJSON(t, s, http.MethodGet, path, memberToken, "")
	if participantDetail.Code != http.StatusOK || !strings.Contains(participantDetail.Body.String(), `"scoreboard":false`) {
		t.Fatalf("CSP participant received manager scoreboard access: %d %s", participantDetail.Code, participantDetail.Body.String())
	}
	if board := doJSON(t, s, http.MethodGet, path+"/scoreboard", memberToken, ""); board.Code != http.StatusForbidden {
		t.Fatalf("CSP participant opened the hidden live board: %d %s", board.Code, board.Body.String())
	}
	request := func(method, suffix, bearer, body string, want int) {
		t.Helper()
		r := doJSON(t, s, method, path+suffix, bearer, body)
		if r.Code != want {
			t.Fatalf("%s %s: %d %s", method, suffix, r.Code, r.Body.String())
		}
	}
	request(http.MethodPost, "/submit", outsiderToken, `{"problemLabel":"A","language":"python/3","source":"print(2)"}`, http.StatusNotFound)
	request(http.MethodPost, "/submit", memberToken, `{"problemLabel":"A","language":"python/3","source":"print(2)"}`, http.StatusAccepted)
	if !s.teamService.ContestRegistered(c.ID, member) {
		t.Fatal("first submission must register attendance")
	}
	request(http.MethodPost, "/register", memberToken, `{"reason":"again"}`, http.StatusConflict)
	request(http.MethodPost, "/register", memberToken, `{"withdrawn":true,"reason":"withdraw"}`, http.StatusOK)
	request(http.MethodPost, "/register", memberToken, `{"withdrawn":true,"reason":"again"}`, http.StatusConflict)
	request(http.MethodPost, "/register", memberToken, `{}`, http.StatusBadRequest)
	request(http.MethodPost, "/register", memberToken, `{"reason":"return"}`, http.StatusOK)
	// A team member cannot edit permissions; the creator can deny access immediately.
	grant := `{"expectedRevision":1,"subjects":[{"kind":"user","id":"` + member.String() + `"}],"permissions":["view"],"effect":"deny","reason":"withdraw access"}`
	request(http.MethodPost, "/acl", memberToken, grant, http.StatusForbidden)
	request(http.MethodPost, "/acl", token, grant, http.StatusOK)
	request(http.MethodPost, "/submit", memberToken, `{"problemLabel":"A","language":"python/3","source":"print(2)"}`, http.StatusNotFound)
	request(http.MethodGet, "", memberToken, "", http.StatusNotFound)
	// Individual edit grants include view, but never permission administration.
	grant = `{"expectedRevision":2,"subjects":[{"kind":"user","id":"` + outsider.String() + `"}],"permissions":["edit"],"effect":"allow","reason":"collaborate"}`
	request(http.MethodPost, "/acl", token, grant, http.StatusOK)
	request(http.MethodPatch, "", outsiderToken, `{"expectedRevision":1,"description":"collaboration","reason":"edit"}`, http.StatusOK)
	request(http.MethodPatch, "", outsiderToken, `{"expectedRevision":1,"description":"stale","reason":"stale edit"}`, http.StatusConflict)
	detail := doJSON(t, s, http.MethodGet, path, outsiderToken, "")
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"configVersion":2`) || !strings.Contains(detail.Body.String(), `"scoreboard":true`) {
		t.Fatalf("contest editor lost current config or scoreboard access: %d %s", detail.Code, detail.Body.String())
	}
	if board := doJSON(t, s, http.MethodGet, path+"/scoreboard", outsiderToken, ""); board.Code != http.StatusOK {
		t.Fatalf("contest editor could not open the live board: %d %s", board.Code, board.Body.String())
	}
	request(http.MethodGet, "/acl", outsiderToken, "", http.StatusForbidden)
}
