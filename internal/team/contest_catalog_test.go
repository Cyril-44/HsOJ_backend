package team

import (
	"testing"
	"time"
)

func TestContestManagerGrantControlsContestACLAndListing(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-time.Hour), now.Add(time.Hour), nil)
	identities := f.service.identities.(*fakeIdentities)
	observer := identities.add("catalog observer")
	identities.roles[observer] = "moderator"
	admin := identities.add("platform admin")
	identities.admins[admin] = true
	identities.roles[admin] = "admin"

	page, err := f.service.ListContests(observer, ContestListQuery{}, nil)
	if err != nil || page.Total != 0 {
		t.Fatalf("private contest appeared before grant: %+v %v", page, err)
	}
	if f.service.CanManageSiteResource(observer, PermContestManageAll) || f.service.CanViewContest(observer, f.contest) {
		t.Fatal("site resource manager unexpectedly passed management gate before grant")
	}

	if _, err = f.service.BatchUpdatePermissions(admin, f.team.ID, "site", []BatchPermissionUpdate{{UserID: observer, Allow: []string{"contest.manage_all"}}}, "grant contest management"); err != nil {
		t.Fatal(err)
	}
	page, err = f.service.ListContests(observer, ContestListQuery{}, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("private contest missing after grant: %+v %v", page, err)
	}
	if len(page.Items[0].Problems) == 0 {
		t.Fatalf("management list omitted contest problem associations: %+v", page.Items[0].Problems)
	}
	if !f.service.CanManageSiteResource(observer, PermContestManageAll) {
		t.Fatal("manager grant was not effective")
	}
	if !f.service.CanViewContest(observer, f.contest) {
		t.Fatal("manager grant did not permit normal contest access")
	}
	access, err := f.service.ContestAccess(observer, f.contest.ID, now)
	if err != nil || !access.Manage || !access.AssignPermissions {
		t.Fatalf("manager grant did not provide contest management: %+v %v", access, err)
	}
	for _, query := range []ContestListQuery{{ProblemSlug: "alpha"}, {ParticipantID: f.userA}} {
		filtered, err := f.service.ListContests(observer, query, nil)
		if err != nil || filtered.Total != 1 {
			t.Fatalf("manager filter omitted accessible contest association: %+v %v", filtered, err)
		}
	}
	if _, err = f.service.BatchUpdatePermissions(admin, f.team.ID, "site", []BatchPermissionUpdate{{UserID: observer, Clear: []string{"contest.manage_all"}}}, "revoke contest management"); err != nil {
		t.Fatal(err)
	}
	page, err = f.service.ListContests(observer, ContestListQuery{}, nil)
	if err != nil || page.Total != 0 || f.service.CanManageSiteResource(observer, PermContestManageAll) {
		t.Fatalf("revoked manager grant remained effective: %+v %v", page, err)
	}
}
