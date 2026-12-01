package api

import (
	"encoding/json"
	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	teamModel "hsoj/internal/team"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSQLContestACLAndInvitations(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "fixture-a", JWTRefreshSecret: "fixture-r"})
	closeFixture(t, s)
	owner, ownerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	member, memberToken := fixUser(t, s, uuid.NewString()+"@example.test")
	outsider, outsiderToken := fixUser(t, s, uuid.NewString()+"@example.test")
	team, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{Name: "ACL fixture", JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.teamService.JoinByUUID(member, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	slug := "contest-access-" + uuid.NewString()[:8]
	contestProblemFixture(t, s, owner.String(), slug, true)
	c, err := s.teamService.CreateContest(owner, teamModel.ContestInput{TeamID: team.ID, Name: "Permission fixture", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: teamModel.FormatCSP, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug}}, AuthorizedProblemIDs: contestProblemIDs(t, s, owner, slug)})
	if err != nil {
		t.Fatal(err)
	}
	base := "/contests/" + c.ID.String()
	req := func(method, path, token string, body any, status int) []byte {
		t.Helper()
		raw := ""
		if body != nil {
			b, _ := json.Marshal(body)
			raw = string(b)
		}
		r := doJSON(t, s, method, path, token, raw)
		if r.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, r.Code, r.Body.String())
		}
		return r.Body.Bytes()
	}
	batch := func(input teamModel.ContestACLChange) teamModel.ContestACLRevision {
		t.Helper()
		b := req("POST", base+"/acl", ownerToken, input, 200)
		var out struct{ Data teamModel.ContestACLRevision }
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}
	if c.ConfigRevision != 1 {
		t.Fatalf("new contest config revision = %d, want 1", c.ConfigRevision)
	}
	req("PATCH", base, ownerToken, map[string]any{"expectedRevision": 1, "description": "edited configuration", "reason": "edit config"}, 200)
	req("PATCH", base, ownerToken, map[string]any{"expectedRevision": 2, "description": "edited configuration", "reason": "no-op config edit"}, 200)
	req("PATCH", base, ownerToken, map[string]any{"expectedRevision": 1, "description": "stale", "reason": "stale config"}, 409)
	configHistoryRaw := req("GET", base+"/history/config?page=1", ownerToken, nil, 200)
	var configHistory struct {
		Data struct {
			Items []teamModel.ContestConfigRevision `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(configHistoryRaw, &configHistory); err != nil || len(configHistory.Data.Items) != 2 {
		t.Fatalf("config history: %+v err=%v", configHistory, err)
	}
	restored := req("POST", base+"/history/config/"+configHistory.Data.Items[1].ID.String()+"/restore", ownerToken, map[string]any{"expectedRevision": 2, "reason": "restore config"}, 200)
	var restoredEnvelope struct {
		Data teamModel.ContestConfigRevision `json:"data"`
	}
	if err := json.Unmarshal(restored, &restoredEnvelope); err != nil || restoredEnvelope.Data.Revision != 3 {
		t.Fatalf("config restore: %+v err=%v", restoredEnvelope, err)
	}
	currentConfig, _ := s.teamService.Contest(c.ID)
	if currentConfig.Description != "" || currentConfig.TeamID != team.ID || currentConfig.ConfigRevision != 3 {
		t.Fatalf("config restore changed the wrong state: %+v", currentConfig)
	}
	req("GET", base, outsiderToken, nil, 404)
	req("GET", base, memberToken, nil, 200)
	req("GET", base+"/acl", memberToken, nil, 403)
	rev := batch(teamModel.ContestACLChange{ExpectedRevision: 1, Subjects: []teamModel.ContestGrantSubject{{Kind: "sitewide"}}, Permissions: []string{"view"}, Effect: "allow", Reason: "sitewide"})
	req("GET", base, outsiderToken, nil, 200)
	root := uuid.Nil
	for _, g := range rev.Items {
		if g.SubjectKind == "sitewide" {
			root = g.ID
		}
	}
	rev = batch(teamModel.ContestACLChange{ExpectedRevision: 2, RevokeIDs: []uuid.UUID{root}, Reason: "withdraw sitewide"})
	req("GET", base, outsiderToken, nil, 404)
	req("GET", base, memberToken, nil, 200)
	req("GET", "/contests?page=1&pageSize=1&q=Permission", memberToken, nil, 200)
	if err = s.teamService.ChangeMemberRole(owner, team.ID, member, teamModel.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	access, err := s.teamService.ContestAccess(member, c.ID, now)
	if err != nil || !access.Manage || access.AssignPermissions {
		t.Fatalf("role-scoped editing: %+v %v", access, err)
	}
	req("POST", base+"/invitations", memberToken, teamModel.ContestInvitationChange{Password: "fixture-password", Reason: "unauthorized"}, 403)
	raw := req("POST", base+"/invitations", ownerToken, teamModel.ContestInvitationChange{Password: "fixture-password", Reason: "invite"}, 200)
	for _, secret := range []string{"fixture-password", "password_hash", "passwordHash"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("invitation response exposed a secret")
		}
	}
	var invite struct{ Data teamModel.ContestInvitation }
	json.Unmarshal(raw, &invite)
	path := "/contests/invitations/" + invite.Data.ID.String()
	req("GET", path, "", nil, 401)
	req("GET", path, outsiderToken, nil, 200)
	req("POST", path+"/accept", outsiderToken, map[string]string{"password": "wrong-password"}, 403)
	req("POST", path+"/accept", outsiderToken, map[string]string{"password": "fixture-password"}, 200)
	if s.teamService.IsMember(team.ID, outsider) {
		t.Fatal("invitation joined the team")
	}
	req("GET", base, outsiderToken, nil, 200)
	deny := batch(teamModel.ContestACLChange{ExpectedRevision: rev.Revision, Subjects: []teamModel.ContestGrantSubject{{Kind: "user", ID: outsider}}, Permissions: []string{"view"}, Effect: "deny", Reason: "deny overrides invitation"})
	req("GET", base, outsiderToken, nil, 404)
	req("POST", path+"/accept", outsiderToken, map[string]string{"password": "fixture-password"}, 403)
	var denyID uuid.UUID
	for _, g := range deny.Items {
		if g.SubjectID == outsider {
			denyID = g.ID
		}
	}
	batch(teamModel.ContestACLChange{ExpectedRevision: deny.Revision, RevokeIDs: []uuid.UUID{denyID}, Reason: "restore invitation access"})
	req("PATCH", base+"/invitations/"+invite.Data.ID.String(), ownerToken, teamModel.ContestInvitationChange{ExpectedRevision: 1, Disabled: true, Reason: "disable"}, 200)
	req("GET", base, outsiderToken, nil, 404)
	req("GET", path, outsiderToken, nil, 404)
	req("PATCH", base+"/invitations/"+invite.Data.ID.String(), ownerToken, teamModel.ContestInvitationChange{ExpectedRevision: 1, Reason: "stale"}, 409)
	req("PATCH", base+"/invitations/"+invite.Data.ID.String(), ownerToken, teamModel.ContestInvitationChange{ExpectedRevision: 2, Reason: "enable"}, 200)
	req("GET", base, outsiderToken, nil, 200)
	// History exposes configuration, never password material; restore appends.
	historyBody := req("GET", base+"/invitations/"+invite.Data.ID.String()+"/history", ownerToken, nil, 200)
	var history struct {
		Data struct {
			Items []teamModel.ContestInvitationRevision
		}
	}
	if err = json.Unmarshal(historyBody, &history); err != nil {
		t.Fatal(err)
	}
	if len(history.Data.Items) != 3 || strings.Contains(string(historyBody), "password") {
		t.Fatal("unsafe or incomplete invitation history")
	}
	restore := func(revision uuid.UUID, expected int) {
		req("POST", base+"/invitations/"+invite.Data.ID.String()+"/restore", ownerToken, map[string]any{"revisionId": revision, "expectedRevision": expected, "reason": "restore invitation"}, 200)
	}
	restore(history.Data.Items[1].ID, 3)
	req("GET", base, outsiderToken, nil, 404)
	restore(history.Data.Items[2].ID, 4)
	req("GET", base, outsiderToken, nil, 200)
	req("GET", base+"/invitations/"+invite.Data.ID.String()+"/history", memberToken, nil, 403)

	// Current membership is read on every request; prior attendance conveys no rights.
	if err = s.teamService.RemoveMember(owner, team.ID, member, "remove", false); err != nil {
		t.Fatal(err)
	}
	req("GET", base, memberToken, nil, 404)
	// ACL rollback appends a revision and does not restore old contest rules.
	current, err := s.teamService.ContestACL(owner, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	description := "current rules"
	if _, err = s.teamService.UpdateContest(owner, c.ID, teamModel.ContestUpdate{Description: &description, Reason: "edit rules"}); err != nil {
		t.Fatal(err)
	}
	next := batch(teamModel.ContestACLChange{ExpectedRevision: current.Revision, Subjects: []teamModel.ContestGrantSubject{{Kind: "user", ID: member}}, Permissions: []string{"edit"}, Effect: "allow", Reason: "temporary collaboration"})
	req("POST", base+"/history/acl/"+current.ID.String()+"/restore", ownerToken, map[string]any{"expectedRevision": next.Revision, "reason": "undo collaboration"}, 200)
	latest, err := s.teamService.ContestACL(owner, c.ID)
	if err != nil || latest.Revision <= next.Revision {
		t.Fatalf("restore must append: %+v %v", latest, err)
	}
	actual, _ := s.teamService.Contest(c.ID)
	if actual.Description != description {
		t.Fatal("ACL restoration rewound contest rules")
	}
	req("GET", base+"/acl/history?page=1", ownerToken, nil, 200)
	req("GET", base+"/acl/history/"+next.ID.String(), ownerToken, nil, 200)
	if _, err = s.stateStore.DB.Exec(`UPDATE contest.contests SET data=jsonb_set(data,'{createdBy}',to_jsonb($2::text)) WHERE id=$1`, c.ID.String(), outsider.String()); err == nil {
		t.Fatal("database allowed ownership transfer")
	}
	// Rule restoration preserves the latest ACL head.
	configHistoryRaw = req("GET", base+"/history/config?page=1", ownerToken, nil, 200)
	if err = json.Unmarshal(configHistoryRaw, &configHistory); err != nil || len(configHistory.Data.Items) < 2 {
		t.Fatalf("updated config history: %+v err=%v", configHistory, err)
	}
	req("POST", base+"/history/config/"+configHistory.Data.Items[1].ID.String()+"/restore", ownerToken, map[string]any{"expectedRevision": currentConfig.ConfigRevision + 1, "reason": "restore rules only"}, 200)
	restoredContest, _ := s.teamService.Contest(c.ID)
	if restoredContest.Description != "" || restoredContest.ACLRevisionID != latest.ID {
		t.Fatal("rule restoration changed ACL")
	}

	// Previously removed mode and independent exposure APIs are unavailable.
	req("POST", base+"/expose", ownerToken, map[string]any{"exposed": true, "reason": "old API"}, 404)
	req("PATCH", base, ownerToken, map[string]any{"participation": "open", "reason": "old field"}, 400)
	// Rate protection and expiry are independent of CAPTCHA policy.
	rateUser, rateToken := fixUser(t, s, uuid.NewString()+"@example.test")
	_ = rateUser
	for i := 0; i < 10; i++ {
		req("POST", path+"/accept", rateToken, map[string]string{"password": "wrong-password"}, 403)
	}
	req("POST", path+"/accept", rateToken, map[string]string{"password": "fixture-password"}, http.StatusTooManyRequests)
}

func TestSQLSiteOnlyOverridesDoNotLeakIntoTeams(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "site-a", JWTRefreshSecret: "site-r"})
	closeFixture(t, s)
	owner, _ := fixUser(t, s, uuid.NewString()+"@example.test")
	member, token := fixUser(t, s, uuid.NewString()+"@example.test")
	created, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{Name: "Site override " + uuid.NewString(), JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.JoinByUUID(member, created.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	const siteOnlyDeny = teamModel.PermDiscussionCreate | teamModel.PermDiscussionReply // persisted mask 768
	raw, _ := json.Marshal(teamModel.Override{Deny: siteOnlyDeny})
	if _, err := s.stateStore.DB.Exec(`INSERT INTO auth.user_overrides(parent_id,id,data) VALUES('site',$1,$2)`, member.String(), raw); err != nil {
		t.Fatal(err)
	}
	for _, permission := range []teamModel.Permission{teamModel.PermDiscussionCreate, teamModel.PermDiscussionReply} {
		if decision := s.teamService.Authorize(member, uuid.Nil, permission); decision.Allowed {
			t.Fatalf("site-only deny %d was ignored: %+v", permission, decision)
		}
		if decision := s.teamService.Authorize(member, created.ID, permission); !decision.Allowed {
			t.Fatalf("site-only deny %d leaked into team scope: %+v", permission, decision)
		}
	}
	global := s.teamService.OverridesFor(uuid.Nil, member, true)
	if len(global.DenyPermissions) != 0 {
		t.Fatalf("site-only override was projected as global: %+v", global)
	}
	response := doJSON(t, s, http.MethodGet, "/auth/me", token, "")
	var envelope struct {
		Data struct {
			DenyPermissions     []string `json:"denyPermissions"`
			SiteDenyPermissions []string `json:"siteDenyPermissions"`
		} `json:"data"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &envelope) != nil || len(envelope.Data.DenyPermissions) != 0 || len(envelope.Data.SiteDenyPermissions) != 2 {
		t.Fatalf("auth/me did not separate global and site policy: %d %s", response.Code, response.Body.String())
	}
	if err := s.auth.SetRole(owner, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.BatchUpdatePermissions(owner, uuid.Nil, "site", []teamModel.BatchPermissionUpdate{{UserID: member, Allow: []string{"discussion.create"}}}, "correct site policy"); err != nil {
		t.Fatal(err)
	}
	site := s.teamService.SiteOverridesFor(member)
	if len(site.AllowPermissions) != 1 || site.AllowPermissions[0] != "discussion.create" || len(site.DenyPermissions) != 1 || site.DenyPermissions[0] != "discussion.reply" {
		t.Fatalf("site update failed to clear only the changed migrated bit: %+v", site)
	}
	global = s.teamService.OverridesFor(uuid.Nil, member, true)
	if len(global.AllowPermissions) != 1 || global.AllowPermissions[0] != "discussion.create" {
		t.Fatalf("site admin edit did not preserve global-edit behavior: %+v", global)
	}
	if decision := s.teamService.Authorize(member, created.ID, teamModel.PermDiscussionCreate); !decision.Allowed {
		t.Fatalf("site admin edit changed team permissions: %+v", decision)
	}
}
