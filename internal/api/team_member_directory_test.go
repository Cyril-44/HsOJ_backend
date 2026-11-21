package api

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	teamModel "hsoj/internal/team"
)

func TestTeamMemberDirectory(t *testing.T) { checkTeamMemberDirectory(t, fixServer(t)) }
func TestSQLTeamMemberDirectory(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, JWTAccessSecret: "member-fixture-a", JWTRefreshSecret: "member-fixture-r", AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour})
	closeFixture(t, s)
	checkTeamMemberDirectory(t, s)
}
func checkTeamMemberDirectory(t *testing.T, s *Server) {
	admin, adminToken := fixUser(t, s, uuid.NewString()+"@example.test")
	if err := s.auth.SetRole(admin, "admin"); err != nil {
		t.Fatal(err)
	}
	owner, token := fixUser(t, s, uuid.NewString()+"@example.test")
	_, otherToken := fixUser(t, s, uuid.NewString()+"@example.test")
	team, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{Name: "Directory", IsPublic: true, JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	var ordinaryID uuid.UUID
	var ordinaryToken string
	for i := 0; i < 7; i++ {
		u, accessToken, err := s.auth.Register(uuid.NewString()+"@example.test", "password1234", fmt.Sprintf("Member %d", i))
		if err != nil {
			t.Fatal(err)
		}
		role := teamModel.RoleMember
		if i == 6 {
			role = teamModel.RoleAdmin
		}
		if err = s.teamService.ChangeMemberRole(owner, team.ID, u.ID, role); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			ordinaryID = u.ID
			ordinaryToken = accessToken
		}
	}
	if _, err := s.teamService.BatchUpdatePermissions(owner, team.ID, "team", []teamModel.BatchPermissionUpdate{{UserID: ordinaryID, Deny: []string{"problem.create"}}}, "local deny"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.BatchUpdatePermissions(admin, team.ID, "site", []teamModel.BatchPermissionUpdate{{UserID: ordinaryID, Deny: []string{"blog.create"}}}, "global deny"); err != nil {
		t.Fatal(err)
	}
	path := "/teams/" + team.ID.String() + "/users"
	read := func(query, credential string, want int) teamModel.MemberPage {
		t.Helper()
		r := doJSON(t, s, "GET", path+query, credential, "")
		if r.Code != want {
			t.Fatalf("directory %s: %d %s", query, r.Code, r.Body.String())
		}
		var envelope struct{ Data teamModel.MemberPage }
		if want == 200 && json.Unmarshal(r.Body.Bytes(), &envelope) != nil {
			t.Fatal("invalid directory JSON")
		}
		if memberPageHasEmail(r.Body.Bytes()) {
			t.Fatal("team directory disclosed email")
		}
		return envelope.Data
	}
	first := read("?q=Member&pageSize=2", token, 200)
	second := read("?q=Member&pageSize=2&page=2", token, 200)
	if first.Total != 7 || first.PageSize != 2 || len(first.Items) != 2 || second.Items[0].UserID == first.Items[0].UserID {
		t.Fatal("pagination/count mismatch", first, second)
	}
	admins := read("?role=admin&q=Member", token, 200)
	if admins.Total != 1 || admins.Items[0].Role != teamModel.RoleAdmin {
		t.Fatal("role filter mismatch", admins)
	}
	managerPage := read("?q="+ordinaryID.String(), token, 200)
	if len(managerPage.Items) != 1 || managerPage.Items[0].DefaultPermissions == nil {
		t.Fatal("manager response omitted defaults")
	}
	defaultSet := map[string]bool{}
	for _, code := range *managerPage.Items[0].DefaultPermissions {
		defaultSet[code] = true
	}
	if !defaultSet["problem.create"] || defaultSet["blog.create"] {
		t.Fatal("reset defaults did not preserve role/global precedence", defaultSet)
	}
	normalMember := read("?q="+ordinaryID.String(), ordinaryToken, 200)
	if len(normalMember.Items) != 1 || normalMember.Items[0].DefaultPermissions != nil {
		t.Fatal("ordinary member received manager-only defaults")
	}
	empty := read("?page=100", token, 200)
	if empty.Total != 8 || len(empty.Items) != 0 {
		t.Fatal("empty page lost total", empty)
	}
	byID := read("?q="+owner.String(), token, 200)
	if byID.Total != 1 || byID.Items[0].UserID != owner {
		t.Fatal("UUID search failed")
	}
	read("?role=made-up", token, 400)
	read("", otherToken, 403)
	read("", adminToken, 200)
}

func memberPageHasEmail(raw []byte) bool {
	var envelope struct {
		Data struct{ Items []map[string]any }
	}
	_ = json.Unmarshal(raw, &envelope)
	for _, item := range envelope.Data.Items {
		if _, ok := item["email"]; ok {
			return true
		}
	}
	return false
}
