package team

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

type fakeIdentities struct {
	users  map[uuid.UUID]string
	roles  map[uuid.UUID]string
	admins map[uuid.UUID]bool
}

func newFakeIdentities() *fakeIdentities {
	return &fakeIdentities{users: map[uuid.UUID]string{}, roles: map[uuid.UUID]string{}, admins: map[uuid.UUID]bool{}}
}

func (f *fakeIdentities) add(name string) uuid.UUID {
	id := uuid.New()
	f.users[id] = name
	f.roles[id] = "user"
	return id
}

func (f *fakeIdentities) IsAdmin(id uuid.UUID) bool { return f.admins[id] }
func (f *fakeIdentities) IsActiveUser(id uuid.UUID) bool {
	_, ok := f.users[id]
	return ok
}
func (f *fakeIdentities) DisplayName(id uuid.UUID) string { return f.users[id] }
func (f *fakeIdentities) Role(id uuid.UUID) string        { return f.roles[id] }

func TestSiteResourceManagerGrants(t *testing.T) {
	service, identities, team, owner, _, _, ordinary := newTeamFixture(t)
	platformAdmin := identities.add("platform")
	identities.admins[platformAdmin] = true
	identities.roles[platformAdmin] = "admin"
	moderator := identities.add("moderator")
	identities.roles[moderator] = "moderator"
	if _, ok := ParsePermission("problem.view_all"); ok {
		t.Fatal("legacy problem view code must not remain a runtime permission")
	}
	if _, ok := ParsePermission("contest.view_all"); ok {
		t.Fatal("legacy contest view code must not remain a runtime permission")
	}

	if _, err := service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{{UserID: ordinary, Allow: []string{"problem.manage_all"}}}, "reject ordinary resource manager grant"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ordinary user must not receive a resource manager grant: %v", err)
	}
	if _, err := service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{{UserID: moderator, Allow: []string{"problem.manage_all"}}}, "grant problem manager"); err != nil {
		t.Fatal(err)
	}
	if service.CanManageSiteResource(ordinary, PermProblemManageAll) || service.CanManageSiteResource(ordinary, PermContestManageAll) {
		t.Fatal("ordinary user must not receive resource management access")
	}
	if !service.CanManageSiteResource(moderator, PermProblemManageAll) || service.CanManageSiteResource(moderator, PermContestManageAll) {
		t.Fatal("problem manager grant must not imply contest management")
	}
	if _, err := service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{{UserID: moderator, Allow: []string{"contest.manage_all"}}}, "grant contest manager"); err != nil {
		t.Fatal(err)
	}
	if !service.CanManageSiteResource(moderator, PermProblemManageAll) || !service.CanManageSiteResource(moderator, PermContestManageAll) {
		t.Fatal("independent moderator grants must enable both resource managers")
	}
	if _, err := service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{{UserID: moderator, Deny: []string{"problem.manage_all"}}}, "deny resource manager grant"); err != nil {
		t.Fatal(err)
	}
	if service.CanManageSiteResource(moderator, PermProblemManageAll) {
		t.Fatal("site deny must override an earlier site allow")
	}
	if _, err := service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{{UserID: moderator, Clear: []string{"problem.manage_all"}}}, "clear resource manager deny"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{{UserID: moderator, Allow: []string{"problem.manage_all"}}}, "restore resource manager grant"); err != nil {
		t.Fatal(err)
	}
	identities.roles[moderator] = "user"
	if service.CanManageSiteResource(moderator, PermProblemManageAll) || service.CanManageSiteResource(moderator, PermContestManageAll) {
		t.Fatal("demoting a moderator must immediately disable stored resource manager grants")
	}
	if service.globalOverrides[moderator].Allow&(PermProblemManageAll|PermContestManageAll) != PermProblemManageAll|PermContestManageAll {
		t.Fatal("demotion must preserve explicit resource manager override data")
	}
	identities.roles[moderator] = "moderator"
	if !service.CanManageSiteResource(moderator, PermProblemManageAll) || !service.CanManageSiteResource(moderator, PermContestManageAll) {
		t.Fatal("restoring moderator role must reactivate stored resource manager grants")
	}
	if !service.CanManageSiteResource(platformAdmin, PermProblemManageAll) {
		t.Fatal("active platform administrator should have implicit resource management access")
	}
	service.siteOverrides[platformAdmin] = Override{Deny: PermProblemManageAll}
	if !service.CanManageSiteResource(platformAdmin, PermProblemManageAll) {
		t.Fatal("resource manager baseline must preserve the administrator baseline")
	}
	for _, update := range []BatchPermissionUpdate{
		{UserID: moderator, Allow: []string{"problem.manage_all"}},
		{UserID: moderator, Deny: []string{"contest.manage_all"}},
		{UserID: moderator, Clear: []string{"problem.manage_all"}},
	} {
		if _, err := service.BatchUpdatePermissions(owner, team.ID, "team", []BatchPermissionUpdate{update}, "reject team resource manager grant"); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("team-scoped resource manager permission must fail: %v", err)
		}
	}
	if _, err := service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{{UserID: platformAdmin, Allow: []string{"problem.manage_all"}}}, "reject platform admin target"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("platform admin must not receive resource manager grant: %v", err)
	}
	if decision := service.Authorize(ordinary, team.ID, PermProblemManageAll); decision.Allowed || decision.Reason != "site_resource_manager_only" {
		t.Fatalf("resource manager grant must not authorize team scope: %+v", decision)
	}
	service.globalOverrides[ordinary] = Override{Allow: PermProblemManageAll | PermContestManageAll}
	teamExplicit, teamEffective, err := service.PermissionSettingsForUsers(t.Context(), team.ID, []uuid.UUID{ordinary})
	if err != nil {
		t.Fatal(err)
	}
	for _, permissions := range [][]string{teamExplicit[ordinary].AllowPermissions, teamExplicit[ordinary].DenyPermissions, teamEffective[ordinary]} {
		for _, code := range permissions {
			if code == "problem.manage_all" || code == "contest.manage_all" {
				t.Fatalf("site resource manager permission must not be exposed as team permission: %v", permissions)
			}
		}
	}
}

func newTeamFixture(t *testing.T) (*Service, *fakeIdentities, Team, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	identities := newFakeIdentities()
	owner, superAdmin, admin, member := identities.add("owner"), identities.add("super"), identities.add("admin"), identities.add("member")
	service := NewService(identities)
	team, err := service.CreateTeam(owner, TeamInput{Name: "Team", IsPublic: true, JoinType: JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	for id, role := range map[uuid.UUID]Role{superAdmin: RoleSuperAdmin, admin: RoleAdmin, member: RoleMember} {
		if err := service.ChangeMemberRole(owner, team.ID, id, role); err != nil {
			t.Fatalf("seed role %v: %v", role, err)
		}
	}
	return service, identities, team, owner, superAdmin, admin, member
}

func TestAuthorizePrecedence(t *testing.T) {
	service, identities, team, owner, _, _, member := newTeamFixture(t)
	outsider := identities.add("outsider")
	platformAdmin := identities.add("platform")
	identities.admins[platformAdmin] = true

	// Team role baseline: members hold blog.create but not team.manage.
	if decision := service.Authorize(member, team.ID, PermBlogCreate); !decision.Allowed || decision.Reason != "team_role:member" {
		t.Fatalf("member baseline: %+v", decision)
	}
	if decision := service.Authorize(member, team.ID, PermTeamManage); decision.Allowed {
		t.Fatalf("member must not manage problems: %+v", decision)
	}
	// Membership without the bit is an explicit deny — no fallthrough to the
	// global baseline for domain resources.
	if decision := service.Authorize(member, team.ID, PermTeamManage); decision.Reason != "team_role_missing" {
		t.Fatalf("deny reason: %+v", decision)
	}
	// Non-members fall through to the global baseline and fail closed.
	if decision := service.Authorize(outsider, team.ID, PermBlogView); decision.Allowed {
		t.Fatalf("outsider must fail closed: %+v", decision)
	}
	if decision := service.Authorize(platformAdmin, team.ID, PermTeamManage); !decision.Allowed {
		t.Fatalf("platform admin baseline: %+v", decision)
	}

	// Layer order: domain override deny beats the member baseline allow, and a
	// global allow does not pierce a domain deny (domain is more specific).
	if _, err := service.BatchUpdatePermissions(owner, team.ID, "team", []BatchPermissionUpdate{{UserID: member, Deny: []string{"blog.create"}}}, "mute spam"); err != nil {
		t.Fatal(err)
	}
	if decision := service.Authorize(member, team.ID, PermBlogCreate); decision.Allowed || decision.Reason != "team_deny_override" {
		t.Fatalf("domain deny override: %+v", decision)
	}
	if _, err := service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{{UserID: member, Allow: []string{"blog.create"}}}, "global allow"); err != nil {
		t.Fatal(err)
	}
	if decision := service.Authorize(member, team.ID, PermBlogCreate); decision.Allowed {
		t.Fatalf("domain deny must beat global allow: %+v", decision)
	}
	// Clearing the domain deny lets the global allow surface.
	if _, err := service.BatchUpdatePermissions(owner, team.ID, "team", []BatchPermissionUpdate{{UserID: member, Clear: []string{"blog.create"}}}, "clear override"); err != nil {
		t.Fatal(err)
	}
	if decision := service.Authorize(member, team.ID, PermBlogCreate); !decision.Allowed || decision.Reason != "global_allow_override" {
		t.Fatalf("global allow override: %+v", decision)
	}

	// Hard gate: blacklist denies even with allow overrides in place.
	if _, err := service.BatchUpdatePermissions(owner, team.ID, "team", []BatchPermissionUpdate{{UserID: member, Allow: []string{"blog.create"}}}, "allow all"); err != nil {
		t.Fatal(err)
	}
	if err := service.Blacklist(team.ID, owner, member, "abuse"); err != nil {
		t.Fatal(err)
	}
	if decision := service.Authorize(member, team.ID, PermBlogCreate); decision.Allowed || decision.Reason != "team_blacklisted" {
		t.Fatalf("blacklist hard gate: %+v", decision)
	}
}

func TestDefaultPermissionsIgnoreLocalOverridesAndKeepGlobalGates(t *testing.T) {
	service, identities, team, owner, _, _, member := newTeamFixture(t)
	if _, err := service.BatchUpdatePermissions(owner, team.ID, "team", []BatchPermissionUpdate{{UserID: member, Deny: []string{"problem.create"}}}, "local deny"); err != nil {
		t.Fatal(err)
	}
	platformAdmin := identities.add("platform")
	identities.admins[platformAdmin] = true
	if _, err := service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{{UserID: member, Deny: []string{"blog.create"}}}, "global deny"); err != nil {
		t.Fatal(err)
	}
	_, got, err := service.PermissionSettingsForUsers(t.Context(), team.ID, []uuid.UUID{member})
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, code := range got[member] {
		set[code] = true
	}
	if !set["problem.create"] {
		t.Fatal("local deny must be ignored when calculating reset defaults")
	}
	if set["blog.create"] {
		t.Fatal("global deny must remain after local overrides are cleared")
	}
}

func TestSiteOverridesDoNotLeakIntoTeamPermissions(t *testing.T) {
	service, identities, team, _, _, admin, member := newTeamFixture(t)
	service.siteOverrides[member] = Override{Deny: PermDiscussionCreate | PermDiscussionReply}
	service.globalOverrides[member] = Override{Allow: PermDiscussionCreate}
	identities.admins[admin] = true

	if decision := service.Authorize(member, uuid.Nil, PermDiscussionCreate); decision.Allowed {
		t.Fatalf("site-only deny must override the global fallback: %+v", decision)
	}
	if decision := service.Authorize(member, uuid.Nil, PermDiscussionReply); decision.Allowed {
		t.Fatalf("site-only reply deny was ignored: %+v", decision)
	}
	if decision := service.Authorize(member, team.ID, PermDiscussionCreate); !decision.Allowed {
		t.Fatalf("site-only deny leaked into team scope and masked global allow: %+v", decision)
	}
	if decision := service.Authorize(member, team.ID, PermDiscussionReply); !decision.Allowed {
		t.Fatalf("site-only deny leaked into team role permissions: %+v", decision)
	}
	effective := service.SiteOverridesFor(member)
	if len(effective.DenyPermissions) != 2 || effective.DenyPermissions[0] != "discussion.create" || effective.DenyPermissions[1] != "discussion.reply" || len(effective.AllowPermissions) != 0 {
		t.Fatalf("site override projection did not preserve the site-specific policy: %+v", effective)
	}
	if _, err := service.BatchUpdatePermissions(admin, uuid.Nil, "site", []BatchPermissionUpdate{{UserID: member, Allow: []string{"discussion.create"}}}, "operator site correction"); err != nil {
		t.Fatal(err)
	}
	effective = service.SiteOverridesFor(member)
	if len(effective.AllowPermissions) != 1 || effective.AllowPermissions[0] != "discussion.create" || len(effective.DenyPermissions) != 1 || effective.DenyPermissions[0] != "discussion.reply" {
		t.Fatalf("site edit did not clear only the changed site-only bit: %+v", effective)
	}
	if decision := service.Authorize(member, team.ID, PermDiscussionCreate); !decision.Allowed {
		t.Fatalf("site edit changed team policy: %+v", decision)
	}
}

func TestJoinByUUIDFlows(t *testing.T) {
	service, identities, _, owner, _, _, _ := newTeamFixture(t)

	open, err := service.CreateTeam(owner, TeamInput{Name: "Open", IsPublic: true, JoinType: JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	invite, err := service.CreateTeam(owner, TeamInput{Name: "Invite", IsPublic: true, JoinType: JoinInvite})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.CreateTeam(owner, TeamInput{Name: "Closed", IsPublic: false, JoinType: JoinClosed})
	if err != nil {
		t.Fatal(err)
	}
	user := identities.add("joiner")

	outcome, err := service.JoinByUUID(user, open.ID, "", "")
	if err != nil || outcome.Status != "joined" || !service.IsMember(open.ID, user) {
		t.Fatalf("open join: %+v %v", outcome, err)
	}
	if outcome, err = service.JoinByUUID(user, open.ID, "", ""); err != nil || outcome.Status != "joined" {
		t.Fatalf("idempotent rejoin: %+v %v", outcome, err)
	}

	if _, err = service.JoinByUUID(user, closed.ID, "", ""); !errors.Is(err, ErrJoinClosed) {
		t.Fatalf("closed join must fail: %v", err)
	}
	if outcome, err = service.JoinByUUID(user, invite.ID, "", "please"); err != nil || outcome.Status != "pending" {
		t.Fatalf("invite request: %+v %v", outcome, err)
	}
	if outcome, err = service.JoinByUUID(user, invite.ID, "", "please again"); err != nil || outcome.Status != "pending" {
		t.Fatalf("duplicate pending request: %+v %v", outcome, err)
	}
	if _, err = service.JoinByUUID(user, invite.ID, "wrong-token", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bad invite token: %v", err)
	}
	if err = service.AddInviteToken(invite.ID, "secret-token"); err != nil {
		t.Fatal(err)
	}
	if outcome, err = service.JoinByUUID(user, invite.ID, "secret-token", ""); err != nil || outcome.Status != "joined" {
		t.Fatalf("invite join with token: %+v %v", outcome, err)
	}

	// Blacklist is permanent: even after the team switches to open joins the
	// banned user is rejected before the join-type check runs.
	banned := identities.add("banned")
	if _, err := service.JoinByUUID(banned, open.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := service.Blacklist(open.ID, owner, banned, "toxic"); err != nil {
		t.Fatal(err)
	}
	if err := service.SetJoinType(open.ID, JoinOpen); err != nil {
		t.Fatal(err)
	}
	if _, err = service.JoinByUUID(banned, open.ID, "", ""); !errors.Is(err, ErrBlacklisted) {
		t.Fatalf("blacklisted join must fail permanently: %v", err)
	}
	if service.IsMember(open.ID, banned) {
		t.Fatal("blacklisted user must not be a member")
	}
}

func TestBatchPermissionsHierarchyAndAtomicity(t *testing.T) {
	service, identities, team, owner, superAdmin, admin, member := newTeamFixture(t)
	platformAdmin := identities.add("platform")
	identities.admins[platformAdmin] = true
	outsider := identities.add("outsider")

	// Admin manages ordinary members.
	views, err := service.BatchUpdatePermissions(admin, team.ID, "team", []BatchPermissionUpdate{
		{UserID: member, Deny: []string{"blog.create", "discussion.reply"}},
	}, "mute spammer")
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 1 || len(views[0].DenyPermissions) != 2 {
		t.Fatalf("unexpected views: %+v", views)
	}
	if decision := service.Authorize(member, team.ID, PermBlogCreate); decision.Allowed {
		t.Fatalf("deny override must apply: %+v", decision)
	}

	// Hierarchy: admin cannot touch a super admin, a peer or themselves; the
	// whole batch is rejected and the valid entry is not applied.
	_, err = service.BatchUpdatePermissions(admin, team.ID, "team", []BatchPermissionUpdate{
		{UserID: member, Clear: []string{"blog.create"}},
		{UserID: superAdmin, Deny: []string{"blog.create"}},
	}, "overreach")
	var rankErr *RankError
	if !errors.As(err, &rankErr) || len(rankErr.Offenders) != 1 || rankErr.Offenders[0] != superAdmin {
		t.Fatalf("expected rank error with super admin offender: %v", err)
	}
	if decision := service.Authorize(member, team.ID, PermBlogCreate); decision.Allowed {
		t.Fatalf("atomicity violated: clear must not apply after rejection: %+v", decision)
	}

	// Super admin cannot touch the owner.
	if _, err = service.BatchUpdatePermissions(superAdmin, team.ID, "team", []BatchPermissionUpdate{
		{UserID: owner, Deny: []string{"blog.create"}},
	}, "overreach"); !errors.As(err, &rankErr) || rankErr.Offenders[0] != owner {
		t.Fatalf("expected rank error with owner offender: %v", err)
	}
	// Owner outranks everyone inside the domain.
	if _, err = service.BatchUpdatePermissions(owner, team.ID, "team", []BatchPermissionUpdate{
		{UserID: superAdmin, Deny: []string{"blog.create"}},
	}, "owner decides"); err != nil {
		t.Fatalf("owner must manage super admins: %v", err)
	}

	// Non-admins and outsiders cannot manage permissions at all.
	if _, err = service.BatchUpdatePermissions(member, team.ID, "team", []BatchPermissionUpdate{
		{UserID: member, Allow: []string{"team.manage"}},
	}, "self promotion"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("member self-service must fail: %v", err)
	}
	if _, err = service.BatchUpdatePermissions(outsider, team.ID, "team", []BatchPermissionUpdate{
		{UserID: member, Deny: []string{"blog.create"}},
	}, "intrusion"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("outsider must fail: %v", err)
	}

	// Site-wide scope is reserved for platform admins and the root owner.
	if _, err = service.BatchUpdatePermissions(admin, team.ID, "site", []BatchPermissionUpdate{
		{UserID: member, Deny: []string{"submission.create"}},
	}, "global reach"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("domain admin global scope must fail: %v", err)
	}
	if _, err = service.BatchUpdatePermissions(platformAdmin, team.ID, "site", []BatchPermissionUpdate{
		{UserID: member, Deny: []string{"submission.create"}},
	}, "site ban"); err != nil {
		t.Fatal(err)
	}
	// Global overrides apply inside every domain, including this team.
	if decision := service.Authorize(member, team.ID, PermSubmissionCreate); decision.Allowed || decision.Reason != "global_deny_override" {
		t.Fatalf("global deny must reach team domain: %+v", decision)
	}

	// Conflicting masks mirror the database CHECK constraint.
	if _, err = service.BatchUpdatePermissions(owner, team.ID, "team", []BatchPermissionUpdate{
		{UserID: member, Allow: []string{"blog.create"}, Deny: []string{"blog.create"}},
	}, "conflict"); !errors.Is(err, ErrConflictingMasks) {
		t.Fatalf("conflicting masks must fail: %v", err)
	}
	if _, err = service.BatchUpdatePermissions(owner, team.ID, "team", []BatchPermissionUpdate{
		{UserID: member, Deny: []string{"not.a.permission"}},
	}, "bad code"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown permission must fail: %v", err)
	}
	if _, err = service.BatchUpdatePermissions(owner, team.ID, "team", []BatchPermissionUpdate{
		{UserID: member, Deny: []string{"blog.create"}},
	}, "  "); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("privileged writes require a reason: %v", err)
	}
}

func TestChangeMemberRoleAndTransferOwner(t *testing.T) {
	service, identities, team, owner, superAdmin, admin, member := newTeamFixture(t)
	outsider := identities.add("outsider")

	// Admin cannot mint admins; super admin can.
	if err := service.ChangeMemberRole(admin, team.ID, member, RoleAdmin); !errors.Is(err, ErrPromotionRequiresSuperAdmin) {
		t.Fatalf("admin promotion must be rejected: %v", err)
	}
	if err := service.ChangeMemberRole(superAdmin, team.ID, member, RoleAdmin); err != nil {
		t.Fatalf("super admin promotion: %v", err)
	}
	if role, _ := service.RoleIn(team.ID, member); role != RoleAdmin {
		t.Fatalf("member should now be admin: %v", role)
	}

	// Admin cannot manage a super admin at all.
	if err := service.ChangeMemberRole(admin, team.ID, superAdmin, RoleMember); !errors.Is(err, ErrRankInsufficient) {
		t.Fatalf("admin demoting super admin must be rejected: %v", err)
	}
	if err := service.ChangeMemberRole(superAdmin, team.ID, owner, RoleMember); !errors.Is(err, ErrRankInsufficient) {
		t.Fatalf("super admin demoting owner must be rejected: %v", err)
	}
	// The owner role moves only through the transfer flow.
	if err := service.ChangeMemberRole(owner, team.ID, member, RoleOwner); !errors.Is(err, ErrOwnerTransferOnly) {
		t.Fatalf("owner via role change must be rejected: %v", err)
	}
	// Inviting non-members is admin-only; owners may appoint outsiders.
	peon := identities.add("peon")
	if err := service.ChangeMemberRole(owner, team.ID, peon, RoleMember); err != nil {
		t.Fatal(err)
	}
	stranger := identities.add("stranger")
	if err := service.ChangeMemberRole(peon, team.ID, stranger, RoleMember); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ordinary member invite must be rejected: %v", err)
	}
	if err := service.ChangeMemberRole(owner, team.ID, outsider, RoleAdmin); err != nil {
		t.Fatalf("owner inviting an outsider as admin: %v", err)
	}
	// Non-members cannot administrate.
	if err := service.ChangeMemberRole(stranger, team.ID, member, RoleMember); !errors.Is(err, ErrForbidden) {
		t.Fatalf("stranger must be rejected: %v", err)
	}

	// Transfer: owner demotes to super admin, new owner takes over.
	if err := service.TransferOwner(owner, team.ID, stranger); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("transfer to non-member must be rejected: %v", err)
	}
	if err := service.TransferOwner(admin, team.ID, member); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-owner transfer must be rejected: %v", err)
	}
	if err := service.TransferOwner(owner, team.ID, member); err != nil {
		t.Fatal(err)
	}
	if role, _ := service.RoleIn(team.ID, member); role != RoleOwner {
		t.Fatalf("new owner role: %v", role)
	}
	if role, _ := service.RoleIn(team.ID, owner); role != RoleSuperAdmin {
		t.Fatalf("previous owner must demote to super admin: %v", role)
	}
	if updated, ok := service.Team(team.ID); !ok || updated.OwnerID != member {
		t.Fatalf("team owner pointer must move: %+v", updated)
	}

	// Site scope is not represented by a synthetic team row.
	if _, ok := service.Team(uuid.Nil); ok {
		t.Fatal("site scope must not create a synthetic team")
	}
	if err := service.TransferOwner(owner, uuid.Nil, member); !errors.Is(err, ErrNotFound) {
		t.Fatalf("site scope is not a team transfer target: %v", err)
	}
}
