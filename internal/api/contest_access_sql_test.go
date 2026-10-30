package api

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/platform/config"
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
	team, err := s.domainService.CreateTeam(owner, domain.TeamInput{Name: "ACL fixture", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.domainService.JoinByUUID(member, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	c, err := s.domainService.CreateContest(owner, domain.ContestInput{DomainID: team.ID, Name: "Permission fixture", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: domain.FormatCSP, Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: "fixture"}}})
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
	batch := func(input domain.ContestACLChange) domain.ContestACLRevision {
		t.Helper()
		b := req("POST", base+"/acl", ownerToken, input, 200)
		var out struct{ Data domain.ContestACLRevision }
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}
	req("GET", base, outsiderToken, nil, 404)
	req("GET", base, memberToken, nil, 200)
	req("GET", base+"/acl", memberToken, nil, 403)
	rev := batch(domain.ContestACLChange{ExpectedRevision: 1, Subjects: []domain.ContestGrantSubject{{Kind: "domain", ID: domain.GlobalDomainID}}, Permissions: []string{"view"}, Effect: "allow", Reason: "sitewide"})
	req("GET", base, outsiderToken, nil, 200)
	root := uuid.Nil
	for _, g := range rev.Items {
		if g.SubjectID == domain.GlobalDomainID {
			root = g.ID
		}
	}
	rev = batch(domain.ContestACLChange{ExpectedRevision: 2, RevokeIDs: []uuid.UUID{root}, Reason: "withdraw sitewide"})
	req("GET", base, outsiderToken, nil, 404)
	req("GET", base, memberToken, nil, 200)
	req("GET", "/contests?page=1&pageSize=1&q=Permission", memberToken, nil, 200)
	if err = s.domainService.ChangeMemberRole(owner, team.ID, member, domain.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	access, err := s.domainService.ContestAccess(member, c.ID, now)
	if err != nil || !access.Manage || access.AssignPermissions {
		t.Fatalf("role-scoped editing: %+v %v", access, err)
	}
	req("POST", base+"/invitations", memberToken, domain.ContestInvitationChange{Password: "fixture-password", Reason: "unauthorized"}, 403)
	raw := req("POST", base+"/invitations", ownerToken, domain.ContestInvitationChange{Password: "fixture-password", Reason: "invite"}, 200)
	for _, secret := range []string{"fixture-password", "password_hash", "passwordHash"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("invitation response exposed a secret")
		}
	}
	var invite struct{ Data domain.ContestInvitation }
	json.Unmarshal(raw, &invite)
	path := "/contest-invitations/" + invite.Data.ID.String()
	req("GET", path, "", nil, 401)
	req("GET", path, outsiderToken, nil, 200)
	req("POST", path+"/accept", outsiderToken, map[string]string{"password": "wrong-password"}, 403)
	req("POST", path+"/accept", outsiderToken, map[string]string{"password": "fixture-password"}, 200)
	if s.domainService.IsMember(team.ID, outsider) {
		t.Fatal("invitation joined the team")
	}
	req("GET", base, outsiderToken, nil, 200)
	deny := batch(domain.ContestACLChange{ExpectedRevision: rev.Revision, Subjects: []domain.ContestGrantSubject{{Kind: "user", ID: outsider}}, Permissions: []string{"view"}, Effect: "deny", Reason: "deny overrides invitation"})
	req("GET", base, outsiderToken, nil, 404)
	req("POST", path+"/accept", outsiderToken, map[string]string{"password": "fixture-password"}, 403)
	var denyID uuid.UUID
	for _, g := range deny.Items {
		if g.SubjectID == outsider {
			denyID = g.ID
		}
	}
	batch(domain.ContestACLChange{ExpectedRevision: deny.Revision, RevokeIDs: []uuid.UUID{denyID}, Reason: "restore invitation access"})
	req("PATCH", base+"/invitations/"+invite.Data.ID.String(), ownerToken, domain.ContestInvitationChange{ExpectedRevision: 1, Disabled: true, Reason: "disable"}, 200)
	req("GET", base, outsiderToken, nil, 404)
	req("GET", path, outsiderToken, nil, 404)
	req("PATCH", base+"/invitations/"+invite.Data.ID.String(), ownerToken, domain.ContestInvitationChange{ExpectedRevision: 1, Reason: "stale"}, 409)
	req("PATCH", base+"/invitations/"+invite.Data.ID.String(), ownerToken, domain.ContestInvitationChange{ExpectedRevision: 2, Reason: "enable"}, 200)
	req("GET", base, outsiderToken, nil, 200)
	// History exposes configuration, never password material; restore appends.
	historyBody := req("GET", base+"/invitations/"+invite.Data.ID.String()+"/history", ownerToken, nil, 200)
	var history struct {
		Data struct {
			Items []domain.ContestInvitationRevision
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
	if err = s.domainService.RemoveMember(owner, team.ID, member, "remove", false); err != nil {
		t.Fatal(err)
	}
	req("GET", base, memberToken, nil, 404)
	// ACL rollback appends a revision and does not restore old contest rules.
	current, err := s.domainService.ContestACL(owner, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	description := "current rules"
	if _, err = s.domainService.UpdateContest(owner, c.ID, domain.ContestUpdate{Description: &description, Reason: "edit rules"}); err != nil {
		t.Fatal(err)
	}
	next := batch(domain.ContestACLChange{ExpectedRevision: current.Revision, Subjects: []domain.ContestGrantSubject{{Kind: "user", ID: member}}, Permissions: []string{"edit"}, Effect: "allow", Reason: "temporary collaboration"})
	var change uuid.UUID
	if err = s.stateStore.DB.QueryRow(`SELECT change_id FROM audit.row_history WHERE table_name='domain.contests' AND entity_id=$1 AND action='ContestACL' ORDER BY id DESC LIMIT 1`, c.ID.String()).Scan(&change); err != nil {
		t.Fatal(err)
	}
	if err = s.stateStore.RollbackChange(context.Background(), change, owner, "undo collaboration"); err != nil {
		t.Fatal(err)
	}
	latest, err := s.domainService.ContestACL(owner, c.ID)
	if err != nil || latest.Revision <= next.Revision {
		t.Fatalf("restore must append: %+v %v", latest, err)
	}
	actual, _ := s.domainService.Contest(c.ID)
	if actual.Description != description {
		t.Fatal("ACL restoration rewound contest rules")
	}
	req("GET", base+"/acl/history?page=1", ownerToken, nil, 200)
	req("GET", base+"/acl/history/"+next.ID.String(), ownerToken, nil, 200)
	if _, err = s.stateStore.DB.Exec(`UPDATE domain.contests SET data=jsonb_set(data,'{createdBy}',to_jsonb($2::text)) WHERE id=$1`, c.ID.String(), outsider.String()); err == nil {
		t.Fatal("database allowed ownership transfer")
	}
	// Rule restoration preserves the latest ACL head.
	if err = s.stateStore.DB.QueryRow(`SELECT change_id FROM audit.row_history WHERE table_name='domain.contests' AND entity_id=$1 AND action='UpdateContest' ORDER BY id DESC LIMIT 1`, c.ID.String()).Scan(&change); err != nil {
		t.Fatal(err)
	}
	if err = s.stateStore.RollbackChange(context.Background(), change, owner, "restore rules only"); err != nil {
		t.Fatal(err)
	}
	restored, _ := s.domainService.Contest(c.ID)
	if restored.Description != "" || restored.ACLRevisionID != latest.ID {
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
