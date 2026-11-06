package audit

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestFilterGroupsAndRawSelectionUnion(t *testing.T) {
	actorA, actorB := uuid.New(), uuid.New()
	at := time.Date(2026, 2, 3, 12, 0, 0, 0, time.UTC)
	events := []struct {
		source, action, summary string
		actor                   uuid.UUID
		at                      time.Time
	}{
		{SourceAuth, "login_success", "auth", actorA, at},
		{SourceUser, "account_update", "account", actorA, at.Add(time.Second)},
		{SourceUser, "drive_upload", "upload", actorB, at.Add(2 * time.Second)},
		{SourceUser, "drive_share", "share", actorB, at.Add(3 * time.Second)},
		{SourceUser, "drivexfoo", "literal-prefix", actorA, at.Add(4 * time.Second)},
		{SourceProblem, "file_upload", "problem-file", actorA, at.Add(5 * time.Second)},
		{SourceAdmin, "role_change", "admin", actorA, at.Add(6 * time.Second)},
	}
	service := New()
	for _, event := range events {
		service.Record(event.source, event.action, event.actor, "", "", event.summary, "", nil)
	}
	// Record uses the current clock; set exact times through the in-memory copy
	// so date bounds are deterministic.
	for i := range service.events {
		service.events[i].OccurredAt = events[i].at
	}

	query := func(filter Filter) []string {
		items, total := service.QueryFiltered(filter, 1, 100)
		if total != len(items) {
			t.Fatalf("total=%d items=%d for %+v", total, len(items), filter)
		}
		summaries := make([]string, 0, len(items))
		for _, item := range items {
			summaries = append(summaries, item.Summary)
		}
		slices.Sort(summaries)
		return summaries
	}
	assertSummaries := func(got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("summaries = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("summaries = %v, want %v", got, want)
			}
		}
	}

	assertSummaries(query(Filter{Groups: []string{GroupAccountSecurity}}), "account", "auth", "literal-prefix")
	assertSummaries(query(Filter{Groups: []string{GroupDriveOperations}}), "share", "upload")
	assertSummaries(query(Filter{
		Sources: []string{SourceProblem}, Actions: []string{SourceAuth + ":login_success"},
		Groups: []string{GroupDriveOperations},
	}), "auth", "problem-file", "share", "upload")

	from := at.Add(3 * time.Second)
	to := at.Add(5 * time.Second)
	assertSummaries(query(Filter{
		Groups: []string{GroupAccountSecurity, GroupDriveOperations}, ActorIDs: []string{actorB.String()},
		From: &from, To: &to,
	}), "share")

	security, total := service.QueryFiltered(Filter{Groups: []string{GroupAccountSecurity}}, 2, 2)
	if total != 3 || len(security) != 1 || security[0].Summary != "auth" {
		t.Fatalf("group paging: total=%d items=%+v", total, security)
	}
	if MatchesGroup(SourceUser, "drivexfoo", GroupDriveOperations) || MatchesGroup(SourceProblem, "file_upload", GroupDriveOperations) {
		t.Fatal("drive group must use a literal drive_ prefix and exclude problem files")
	}
	if MatchesGroup(SourceUser, "drive_upload", "invalid") {
		t.Fatal("unknown groups must not match")
	}
}
