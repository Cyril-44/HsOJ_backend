package domain

import (
	"github.com/google/uuid"
	"testing"
	"time"
)

func TestContestACLDenyRolesExpiryAndOwnership(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-time.Hour), now.Add(time.Hour), nil)
	service := f.service
	other := service.identities.(*fakeIdentities).add("other")
	rev := 1
	apply := func(subject uuid.UUID, kind, permission, effect string, roles []Role, expiry *time.Time) ContestACLRevision {
		t.Helper()
		r, err := service.BatchContestGrants(f.owner, f.contest.ID, ContestACLChange{ExpectedRevision: rev, Subjects: []ContestGrantSubject{{Kind: kind, ID: subject}}, Permissions: []string{permission}, Effect: effect, DomainRoles: roles, ExpiresAt: expiry, Reason: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		rev = r.Revision
		return r
	}
	access := func(user uuid.UUID, view, edit, assign bool) {
		t.Helper()
		a, err := service.ContestAccess(user, f.contest.ID, now)
		if !view {
			if err == nil {
				t.Fatalf("expected hidden contest for %s", user)
			}
			return
		}
		if err != nil || a.Manage != edit || a.AssignPermissions != assign {
			t.Fatalf("access %+v %v", a, err)
		}
	}
	access(other, false, false, false)
	access(f.owner, true, true, true)
	access(f.userA, true, false, false)
	apply(other, "user", "edit", "allow", nil, nil)
	access(other, true, true, false)
	apply(other, "user", "edit", "deny", nil, nil)
	access(other, false, false, false)
	apply(other, "user", "view", "allow", nil, nil)
	access(other, true, false, false)
	apply(GlobalDomainID, "domain", "view", "deny", nil, nil)
	access(other, false, false, false)
	access(f.owner, true, true, true)
	// The global deny also wins over team edit grants.
	if err := service.ChangeMemberRole(f.owner, f.team.ID, f.userA, RoleAdmin); err != nil {
		t.Fatal(err)
	}
	access(f.userA, false, false, false)
	apply(GlobalDomainID, "domain", "view", "allow", nil, nil)
	access(f.userA, true, true, false)
	if err := service.ChangeMemberRole(f.owner, f.team.ID, f.userA, RoleMember); err != nil {
		t.Fatal(err)
	}
	access(f.userA, true, false, false)
	// A different team's membership is evaluated dynamically by its explicit role set.
	team, err := service.CreateTeam(f.owner, TeamInput{Name: "Collaborators", JoinType: JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	apply(team.ID, "domain", "edit", "allow", []Role{RoleAdmin}, nil)
	if _, err = service.JoinByUUID(other, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	access(other, true, false, false)
	if err = service.ChangeMemberRole(f.owner, team.ID, other, RoleAdmin); err != nil {
		t.Fatal(err)
	}
	// The personal edit denial remains stronger than the new role grant.
	access(other, true, false, false)
	apply(other, "user", "edit", "allow", nil, nil)
	access(other, true, true, false)
	future := now.Add(time.Hour)
	r := apply(other, "user", "view", "deny", nil, &future)
	access(other, false, false, false)
	// Move expiry in this isolated in-memory fixture to test the same current decision.
	for i := range service.contestACLs[f.contest.ID][len(service.contestACLs[f.contest.ID])-1].Items {
		g := &service.contestACLs[f.contest.ID][len(service.contestACLs[f.contest.ID])-1].Items[i]
		if g.SubjectID == other && g.Permission == "view" && g.Effect == "deny" {
			past := now.Add(-time.Hour)
			g.ExpiresAt = &past
		}
	}
	access(other, true, true, false)
	if _, err = service.BatchContestGrants(other, f.contest.ID, ContestACLChange{ExpectedRevision: r.Revision, Reason: "editor cannot assign"}); err != ErrForbidden {
		t.Fatalf("editor changed access: %v", err)
	}
	if _, err = service.BatchContestGrants(f.owner, f.contest.ID, ContestACLChange{ExpectedRevision: 1, Reason: "stale"}); err != ErrContestACLConflict {
		t.Fatalf("stale overwrite: %v", err)
	}
	// Updating rules never discards the independent ACL head.
	before, _ := service.ContestACL(f.owner, f.contest.ID)
	name := "Updated name"
	if _, err = service.UpdateContest(f.owner, f.contest.ID, ContestUpdate{Name: &name, Reason: "rename"}); err != nil {
		t.Fatal(err)
	}
	after, _ := service.ContestACL(f.owner, f.contest.ID)
	if after.ID != before.ID {
		t.Fatal("content update changed authorization")
	}
}
