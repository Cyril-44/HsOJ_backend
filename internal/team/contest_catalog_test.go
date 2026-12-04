package team

import (
	"testing"
	"time"
)

func TestContestCatalogGrantIsReadOnlyAndRevocable(t *testing.T) {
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
	if f.service.CanViewCatalog(observer, PermContestViewAll) || f.service.CanViewContest(observer, f.contest) {
		t.Fatal("catalog viewer unexpectedly passed overview gate before grant")
	}

	if _, err = f.service.BatchUpdatePermissions(admin, f.team.ID, "site", []BatchPermissionUpdate{{UserID: observer, Allow: []string{"contest.view_all"}}}, "grant contest catalog"); err != nil {
		t.Fatal(err)
	}
	page, err = f.service.ListContests(observer, ContestListQuery{}, nil)
	if err != nil || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("private contest missing after grant: %+v %v", page, err)
	}
	if len(page.Items[0].Problems) != 0 {
		t.Fatalf("catalog list exposed linked problem associations: %+v", page.Items[0].Problems)
	}
	if !f.service.CanViewCatalog(observer, PermContestViewAll) {
		t.Fatal("catalog grant was not effective for the overview fallback")
	}
	if f.service.CanViewContest(observer, f.contest) {
		t.Fatal("catalog grant changed ordinary contest visibility")
	}
	if _, err = f.service.ContestAccess(observer, f.contest.ID, now); err == nil {
		t.Fatal("catalog grant enabled contest participation/access")
	}
	for _, query := range []ContestListQuery{{ProblemSlug: "alpha"}, {ParticipantID: f.userA}} {
		filtered, err := f.service.ListContests(observer, query, nil)
		if err != nil || filtered.Total != 0 {
			t.Fatalf("observer filter disclosed private association: %+v %v", filtered, err)
		}
	}
	if _, err = f.service.BatchUpdatePermissions(admin, f.team.ID, "site", []BatchPermissionUpdate{{UserID: observer, Clear: []string{"contest.view_all"}}}, "revoke contest catalog"); err != nil {
		t.Fatal(err)
	}
	page, err = f.service.ListContests(observer, ContestListQuery{}, nil)
	if err != nil || page.Total != 0 || f.service.CanViewCatalog(observer, PermContestViewAll) {
		t.Fatalf("revoked catalog grant remained effective: %+v %v", page, err)
	}
}
