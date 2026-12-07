package team

import (
	"testing"
	"time"
)

func setContestGrant(t *testing.T, f *contestFixture, subject ContestGrantSubject, permission, effect string, expiresAt *time.Time, expected int) {
	t.Helper()
	_, err := f.service.BatchContestGrants(f.owner, f.contest.ID, ContestACLChange{
		ExpectedRevision: expected,
		Subjects:         []ContestGrantSubject{subject},
		Permissions:      []string{permission},
		Effect:           effect,
		ExpiresAt:        expiresAt,
		Reason:           "batch authorization test",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestContestBatchTestDefaultAndExplicitRules(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now, now.Add(time.Hour), nil)
	identities := f.service.identities.(*fakeIdentities)
	viewer := identities.add("viewer")
	editor := identities.add("editor")
	aclViewer := ContestGrantSubject{Kind: "user", ID: viewer}
	aclEditor := ContestGrantSubject{Kind: "user", ID: editor}

	if _, err := f.service.BatchContestGrants(f.owner, f.contest.ID, ContestACLChange{ExpectedRevision: 1, Subjects: []ContestGrantSubject{aclViewer}, Permissions: []string{"view"}, Effect: "allow", Reason: "grant contest view"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.BatchContestGrants(f.owner, f.contest.ID, ContestACLChange{ExpectedRevision: 2, Subjects: []ContestGrantSubject{aclEditor}, Permissions: []string{"edit"}, Effect: "allow", Reason: "grant contest edit"}); err != nil {
		t.Fatal(err)
	}
	if access, err := f.service.ContestAccess(viewer, f.contest.ID, now); err != nil || access.BatchTest {
		t.Fatalf("fully open viewer should require explicit batch grant: %+v %v", access, err)
	}
	if access, err := f.service.ContestAccess(editor, f.contest.ID, now); err != nil || !access.BatchTest {
		t.Fatalf("contest editor should be able to batch test: %+v %v", access, err)
	}
	if _, err := f.service.ContestBatchTarget(viewer, f.contest.ID, now); err == nil {
		t.Fatal("fully open default unexpectedly allowed batch creation")
	}
	setContestGrant(t, f, aclViewer, "batch_test", "allow", nil, 3)
	if access, err := f.service.ContestAccess(viewer, f.contest.ID, now); err != nil || !access.BatchTest {
		t.Fatalf("explicit fully open grant should allow from start: %+v %v", access, err)
	}

	// Explicit deny overrides a viewer grant and local editor creation access,
	// while a site manager/owner remains exempt.
	setContestGrant(t, f, aclViewer, "batch_test", "deny", nil, 4)
	setContestGrant(t, f, aclEditor, "batch_test", "deny", nil, 5)
	if access, err := f.service.ContestAccess(viewer, f.contest.ID, now); err != nil || access.BatchTest {
		t.Fatalf("explicit viewer deny was ignored: %+v %v", access, err)
	}
	if access, err := f.service.ContestAccess(editor, f.contest.ID, now); err != nil || access.BatchTest {
		t.Fatalf("explicit editor deny was ignored: %+v %v", access, err)
	}
	if _, _, err := f.service.ContestBatchReadTarget(editor, f.contest.ID, now); err != nil {
		t.Fatalf("manager/editor should retain batch read despite create deny: %v", err)
	}
	if access, err := f.service.ContestAccess(f.owner, f.contest.ID, now); err != nil || !access.BatchTest {
		t.Fatalf("owner should be exempt from batch deny: %+v %v", access, err)
	}
	if _, err := f.service.ContestBatchTarget(viewer, f.contest.ID, now); err == nil {
		t.Fatal("target resolver ignored explicit deny")
	}
}

func TestContestBatchTestExplicitGrantRequiresViewAndDenyWins(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-time.Hour), now.Add(time.Hour), nil)
	viewer := f.service.identities.(*fakeIdentities).add("viewer")
	viewerSubject := ContestGrantSubject{Kind: "user", ID: viewer}
	setContestGrant(t, f, viewerSubject, "batch_test", "allow", nil, 1)
	if _, err := f.service.ContestBatchTarget(viewer, f.contest.ID, now); err == nil {
		t.Fatal("batch grant without contest view unexpectedly allowed creation")
	}
	if _, _, err := f.service.ContestBatchReadTarget(viewer, f.contest.ID, now); err == nil {
		t.Fatal("batch grant without contest view unexpectedly allowed reading")
	}
	setContestGrant(t, f, viewerSubject, "view", "allow", nil, 2)
	setContestGrant(t, f, viewerSubject, "batch_test", "deny", nil, 3)
	if _, err := f.service.ContestBatchTarget(viewer, f.contest.ID, now); err == nil {
		t.Fatal("explicit batch deny did not take precedence over allow")
	}
}

func TestContestBatchTestOtherFormatsRequireExplicitPostContestGrant(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatACM, now.Add(-2*time.Hour), now.Add(time.Hour), nil)
	identities := f.service.identities.(*fakeIdentities)
	viewer := identities.add("viewer")
	if _, err := f.service.BatchContestGrants(f.owner, f.contest.ID, ContestACLChange{ExpectedRevision: 1, Subjects: []ContestGrantSubject{{Kind: "user", ID: viewer}}, Permissions: []string{"view"}, Effect: "allow", Reason: "grant contest access"}); err != nil {
		t.Fatal(err)
	}
	if access, err := f.service.ContestAccess(viewer, f.contest.ID, now); err != nil || access.BatchTest {
		t.Fatalf("ordinary ACM viewer should not get default batch access: %+v %v", access, err)
	}
	expires := now.Add(2 * time.Hour)
	setContestGrant(t, f, ContestGrantSubject{Kind: "user", ID: viewer}, "batch_test", "allow", &expires, 2)
	if access, err := f.service.ContestAccess(viewer, f.contest.ID, now); err != nil || access.BatchTest {
		t.Fatalf("explicit ACM grant must not reveal live/sealed results: %+v %v", access, err)
	}
	end := f.contest.EndsAt.Add(time.Second)
	if access, err := f.service.ContestAccess(viewer, f.contest.ID, end); err != nil || !access.BatchTest {
		t.Fatalf("explicit batch allow should grant access after contest: %+v %v", access, err)
	}
	if access, err := f.service.ContestAccess(viewer, f.contest.ID, expires); err != nil || access.BatchTest {
		t.Fatalf("expired batch grant remained active: %+v %v", access, err)
	}
}

func TestContestBatchTestDoesNotBypassFullyOpenStart(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(time.Hour), now.Add(2*time.Hour), nil)
	viewer := f.service.identities.(*fakeIdentities).add("viewer")
	if _, err := f.service.BatchContestGrants(f.owner, f.contest.ID, ContestACLChange{ExpectedRevision: 1, Subjects: []ContestGrantSubject{{Kind: "user", ID: viewer}}, Permissions: []string{"view"}, Effect: "allow", Reason: "grant contest access"}); err != nil {
		t.Fatal(err)
	}
	setContestGrant(t, f, ContestGrantSubject{Kind: "user", ID: viewer}, "batch_test", "allow", nil, 2)
	if access, err := f.service.ContestAccess(viewer, f.contest.ID, now); err != nil || access.BatchTest {
		t.Fatalf("explicit batch grant bypassed contest start: %+v %v", access, err)
	}
}

func TestContestBatchTestRequiresContestView(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-time.Hour), now.Add(time.Hour), nil)
	viewer := f.service.identities.(*fakeIdentities).add("no view")
	if _, err := f.service.ContestBatchTarget(viewer, f.contest.ID, now); err == nil {
		t.Fatal("batch target was exposed without contest view access")
	}
}
