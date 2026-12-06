package team

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeSubmissions struct {
	byContest map[uuid.UUID][]ContestSubmission
}

func (f *fakeSubmissions) ContestSubmissions(contestID uuid.UUID) []ContestSubmission {
	return f.byContest[contestID]
}

type contestFixture struct {
	service *Service
	team    Team
	owner   uuid.UUID
	userA   uuid.UUID
	userB   uuid.UUID
	contest Contest
	feed    *fakeSubmissions
}

func newContestFixture(t *testing.T, format ContestFormat, startsAt, endsAt time.Time, extra func(*ContestInput)) *contestFixture {
	t.Helper()
	identities := newFakeIdentities()
	owner, userA, userB := identities.add("owner"), identities.add("a"), identities.add("b")
	service := NewService(identities)
	team, err := service.CreateTeam(owner, TeamInput{Name: "Team", IsPublic: true, JoinType: JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	input := ContestInput{
		TeamID: team.ID, Name: "Contest", StartsAt: startsAt, EndsAt: endsAt,
		Format: format, Problems: []ContestProblem{
			{Label: "A", ProblemSlug: "alpha", Points: 100},
			{Label: "B", ProblemSlug: "beta", Points: 100},
		},
	}
	if format == FormatACM || format == FormatCF {
		input.FreezeMinutes, input.PenaltyMinutes = 60, 20
	}
	if extra != nil {
		extra(&input)
	}
	contest, err := service.CreateContest(owner, input)
	if err != nil {
		t.Fatal(err)
	}
	// Domain-member contests: the contestants join the open team first.
	for _, user := range []uuid.UUID{userA, userB} {
		if _, err := service.JoinByUUID(user, team.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		if err := service.Register(user, contest.ID); err != nil {
			t.Fatal(err)
		}
	}
	feed := &fakeSubmissions{byContest: map[uuid.UUID][]ContestSubmission{}}
	service.SetSubmissionSource(feed)
	return &contestFixture{service: service, team: team, owner: owner, userA: userA, userB: userB, contest: contest, feed: feed}
}

func TestCreateContestRequiresContestCreatePermission(t *testing.T) {
	identities := newFakeIdentities()
	owner, member := identities.add("owner"), identities.add("member")
	service := NewService(identities)
	team, err := service.CreateTeam(owner, TeamInput{Name: "T", JoinType: JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ChangeMemberRole(owner, team.ID, member, RoleMember); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, err = service.CreateContest(member, ContestInput{
		TeamID: team.ID, Name: "X", StartsAt: now, EndsAt: now.Add(time.Hour),
		Format: FormatFullyOpen, Problems: []ContestProblem{{Label: "A", ProblemSlug: "a"}},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("member must not create contests: %v", err)
	}
	// NOI contests must declare a per-problem submission cap.
	_, err = service.CreateContest(owner, ContestInput{
		TeamID: team.ID, Name: "X", StartsAt: now, EndsAt: now.Add(time.Hour),
		Format: FormatNOI, Problems: []ContestProblem{{Label: "A", ProblemSlug: "a"}},
	})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("noi without cap must be rejected: %v", err)
	}
	if _, err = service.CreateContest(owner, ContestInput{
		TeamID: team.ID, Name: "X", StartsAt: now, EndsAt: now, Format: FormatACM,
		Problems: []ContestProblem{{Label: "A", ProblemSlug: "a"}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("zero-length window must be rejected: %v", err)
	}
}

func TestContestSubmitGate(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatNOI, now.Add(-time.Hour), now.Add(time.Hour), func(input *ContestInput) {
		input.MaxSubmissionsPerProblem = 2
	})
	outsider := f.service.identities.(*fakeIdentities).add("outsider")

	if _, _, err := f.service.ResolveSubmitTarget(outsider, f.contest.ID, "A", 0, now); !errors.Is(err, ErrContestNotFound) {
		t.Fatalf("unregistered submitter: %v", err)
	}
	if _, _, err := f.service.ResolveSubmitTarget(f.userA, f.contest.ID, "Z", 0, now); !errors.Is(err, ErrContestNotFound) {
		t.Fatalf("unknown label: %v", err)
	}
	if _, _, err := f.service.ResolveSubmitTarget(f.userA, f.contest.ID, "A", 2, now); !errors.Is(err, ErrSubmissionLimit) {
		t.Fatalf("cap must be enforced: %v", err)
	}
	if _, _, err := f.service.ResolveSubmitTarget(f.userA, f.contest.ID, "A", 1, now); err != nil {
		t.Fatalf("under cap must pass: %v", err)
	}
	if _, _, err := f.service.ResolveSubmitTarget(f.userA, f.contest.ID, "A", 0, now.Add(2*time.Hour)); !errors.Is(err, ErrContestNotRunning) {
		t.Fatalf("after the window: %v", err)
	}
	if _, _, err := f.service.ResolveSubmitTarget(f.userA, f.contest.ID, "A", 0, now.Add(-2*time.Hour)); !errors.Is(err, ErrContestNotRunning) {
		t.Fatalf("before the window: %v", err)
	}
	// Per-problem caps tighten the contest-wide cap.
	f.contest.Problems[0].MaxSubmissions = 1
	f.service.mu.Lock()
	f.service.contests[f.contest.ID] = &f.contest
	f.service.mu.Unlock()
	if _, _, err := f.service.ResolveSubmitTarget(f.userA, f.contest.ID, "A", 1, now); !errors.Is(err, ErrSubmissionLimit) {
		t.Fatalf("problem-level cap must be enforced: %v", err)
	}
}

func TestHasActiveContestProblem(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-time.Minute), now.Add(time.Hour), nil)
	outsider := f.service.identities.(*fakeIdentities).add("outsider")

	if !f.service.HasActiveContestProblem(f.userA, "alpha", now) {
		t.Fatal("registered participant must bypass while running")
	}
	if f.service.HasActiveContestProblem(outsider, "alpha", now) {
		t.Fatal("unregistered user must not bypass")
	}
	if f.service.HasActiveContestProblem(f.userA, "unknown-slug", now) {
		t.Fatal("unlinked problem must not bypass")
	}
	if f.service.HasActiveContestProblem(f.userA, "alpha", now.Add(2*time.Hour)) {
		t.Fatal("bypass must expire after the contest ends")
	}
	if f.service.HasActiveContestProblem(f.userA, "alpha", now.Add(-time.Hour)) {
		t.Fatal("bypass must not apply before the contest starts")
	}
}

func TestScoreboardFullyOpen(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-2*time.Hour), now.Add(time.Hour), nil)
	f.feed.byContest[f.contest.ID] = []ContestSubmission{
		{UserID: f.userA, ProblemSlug: "alpha", CreatedAt: now.Add(-90 * time.Minute), Verdict: "accepted", Status: "done", Score: 100},
		{UserID: f.userA, ProblemSlug: "beta", CreatedAt: now.Add(-60 * time.Minute), Verdict: "wrong_answer", Status: "done", Score: 30},
		{UserID: f.userB, ProblemSlug: "alpha", CreatedAt: now.Add(-80 * time.Minute), Verdict: "accepted", Status: "done", Score: 100},
		{UserID: f.userB, ProblemSlug: "beta", CreatedAt: now.Add(-30 * time.Minute), Verdict: "accepted", Status: "done", Score: 100},
		// Best-score basis: an earlier weaker run is superseded.
		{UserID: f.userB, ProblemSlug: "beta", CreatedAt: now.Add(-75 * time.Minute), Verdict: "wrong_answer", Status: "done", Score: 40},
	}
	board, err := f.service.Scoreboard(f.userA, f.contest.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Entries) != 2 || board.Entries[0].Rank != 1 || board.Entries[1].Rank != 2 {
		t.Fatalf("unexpected ranks: %+v", board.Entries)
	}
	top, second := board.Entries[0], board.Entries[1]
	if top.UserID != f.userB || top.TotalScore != 200 || top.SolvedCount != 2 {
		t.Fatalf("leader must be userB with 200: %+v", top)
	}
	if second.UserID != f.userA || second.TotalScore != 130 {
		t.Fatalf("userA keeps best partial score: %+v", second)
	}
	if board.Freeze.IsFrozen {
		t.Fatal("fully_open never freezes")
	}
}

func TestScoreboardCSPHiddenThenLastBasis(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatCSP, now.Add(-2*time.Hour), now.Add(time.Hour), nil)
	f.feed.byContest[f.contest.ID] = []ContestSubmission{
		{UserID: f.userA, ProblemSlug: "alpha", CreatedAt: now.Add(-90 * time.Minute), Verdict: "wrong_answer", Status: "done", Score: 40},
		{UserID: f.userA, ProblemSlug: "alpha", CreatedAt: now.Add(-30 * time.Minute), Verdict: "wrong_answer", Status: "done", Score: 90},
	}
	// During the contest the board is sealed for ordinary participants...
	if _, err := f.service.Scoreboard(f.userA, f.contest.ID, now); !errors.Is(err, ErrScoreboardHidden) {
		t.Fatalf("csp board must be hidden during the contest: %v", err)
	}
	// Managers can inspect the live board while participant results remain sealed.
	if board, err := f.service.Scoreboard(f.owner, f.contest.ID, now); err != nil || board.Entries[0].TotalScore != 90 {
		t.Fatal("CSP manager board unavailable", err)
	}
	// After the contest ends the board becomes public and keeps the
	// last-submission basis.
	board, err := f.service.Scoreboard(f.userA, f.contest.ID, now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if board.Entries[0].TotalScore != 90 || board.Entries[0].Problems[0].Score != 90 {
		t.Fatalf("last submission must win: %+v", board.Entries[0])
	}
}

func TestScoreboardACMFreeze(t *testing.T) {
	now := time.Now().UTC()
	// Three-hour contest freezing its final hour: freeze starts in 30 minutes.
	f := newContestFixture(t, FormatACM, now.Add(-90*time.Minute), now.Add(30*time.Minute), nil)
	feed := []ContestSubmission{
		// userA: one wrong then accepted on A at minute 30 -> penalty 30+20.
		{UserID: f.userA, ProblemSlug: "alpha", CreatedAt: now.Add(-80 * time.Minute), Verdict: "wrong_answer", Status: "done", Score: 0},
		{UserID: f.userA, ProblemSlug: "alpha", CreatedAt: now.Add(-60 * time.Minute), Verdict: "accepted", Status: "done", Score: 100},
		// userB: accepted on A at minute 55 with no wrongs -> penalty 55.
		{UserID: f.userB, ProblemSlug: "alpha", CreatedAt: now.Add(-35 * time.Minute), Verdict: "accepted", Status: "done", Score: 100},
		// Late sealed submissions inside the freeze window.
		{UserID: f.userB, ProblemSlug: "beta", CreatedAt: now.Add(-10 * time.Minute), Verdict: "accepted", Status: "done", Score: 100},
	}
	f.feed.byContest[f.contest.ID] = feed

	board, err := f.service.Scoreboard(f.userA, f.contest.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if !board.Freeze.IsFrozen {
		t.Fatal("acm board must be frozen inside the freeze window")
	}
	var entryA, entryB ScoreboardEntry
	for _, entry := range board.Entries {
		if entry.UserID == f.userA {
			entryA = entry
		}
		if entry.UserID == f.userB {
			entryB = entry
		}
	}
	if entryA.SolvedCount != 1 || entryA.PenaltyMinutes != 50 {
		t.Fatalf("userA penalty must be 30+1*20: %+v", entryA)
	}
	if entryB.SolvedCount != 1 || entryB.PenaltyMinutes != 55 {
		t.Fatalf("userB sealed B must not count yet: %+v", entryB)
	}
	if !entryB.Problems[1].Frozen {
		t.Fatalf("sealed cell must be flagged: %+v", entryB.Problems[1])
	}
	// Fewer penalty minutes rank first on ties.
	if board.Entries[0].UserID != f.userA {
		t.Fatalf("tie broken by penalty: %+v", board.Entries)
	}

	// The manager sees the live board with the seal bypassed.
	live, err := f.service.Scoreboard(f.owner, f.contest.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if live.Freeze.Bypassed != true {
		t.Fatalf("manager bypass flag: %+v", live.Freeze)
	}
	for _, entry := range live.Entries {
		if entry.UserID == f.userB && (entry.SolvedCount != 2 || entry.Problems[1].Frozen) {
			t.Fatalf("manager must see userB's sealed acceptance: %+v", entry)
		}
	}

	// Early unfreeze reveals the board for everyone.  UnfreezeScoreboard
	// stamps the real clock, so view from an instant strictly after it.
	if err := f.service.UnfreezeScoreboard(f.owner, f.contest.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	revealed, err := f.service.Scoreboard(f.userA, f.contest.ID, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if revealed.Freeze.IsFrozen {
		t.Fatal("board must be unfrozen after the manager reveals it")
	}
	for _, entry := range revealed.Entries {
		if entry.UserID == f.userB && entry.SolvedCount != 2 {
			t.Fatalf("unfrozen board must count B: %+v", entry)
		}
	}
}

func TestScoreboardDomainVisibilityGuards(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-time.Hour), now.Add(time.Hour), nil)
	identities := f.service.identities.(*fakeIdentities)
	outsider := identities.add("outsider")
	banned := identities.add("banned")
	if _, err := f.service.JoinByUUID(banned, f.team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.service.Register(banned, f.contest.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.service.Blacklist(f.team.ID, f.owner, banned, "cheating"); err != nil {
		t.Fatal(err)
	}
	// Registered participants may see a domain board even without membership.
	if _, err := f.service.Scoreboard(f.userA, f.contest.ID, now); err != nil {
		t.Fatalf("registered participant must see the board: %v", err)
	}
	// Outsiders without membership or registration may not.
	if _, err := f.service.Scoreboard(outsider, f.contest.ID, now); !errors.Is(err, ErrForbidden) {
		t.Fatalf("outsider must be rejected: %v", err)
	}
	// Blacklisted users never see the board, even after registering.
	if _, err := f.service.Scoreboard(banned, f.contest.ID, now); !errors.Is(err, ErrForbidden) {
		t.Fatalf("blacklisted viewer must be rejected: %v", err)
	}
	// Cross-domain lookups are 404s, not leaks.
	if _, err := f.service.Scoreboard(f.userA, uuid.New(), now); !errors.Is(err, ErrContestNotFound) {
		t.Fatalf("mismatched domain must be a 404: %v", err)
	}
}

func TestScoreboardSelectsMatchingSubmissionAndRuntime(t *testing.T) {
	start := time.Now().UTC().Add(-time.Hour)
	first, best, last := uuid.New(), uuid.New(), uuid.New()
	items := []ContestSubmission{
		{ID: first, ProblemSlug: "alpha", Status: "done", Verdict: "wrong_answer", Score: 30, TotalTimeMS: 11, CreatedAt: start.Add(time.Minute)},
		{ID: best, ProblemSlug: "alpha", Status: "done", Verdict: "accepted", Score: 100, TotalTimeMS: 22, CreatedAt: start.Add(2 * time.Minute)},
		{ID: last, ProblemSlug: "alpha", Status: "done", Verdict: "wrong_answer", Score: 50, TotalTimeMS: 33, CreatedAt: start.Add(3 * time.Minute)},
		{ID: uuid.New(), ProblemSlug: "alpha", Status: "running", Verdict: "running", Score: 100, TotalTimeMS: 999, CreatedAt: start.Add(4 * time.Minute)},
	}
	for _, format := range []ContestFormat{FormatFullyOpen, FormatNOI, FormatCF, FormatCSP, FormatACM} {
		c := Contest{Format: format, StartsAt: start, PenaltyMinutes: 20, Problems: []ContestProblem{{Label: "A", ProblemSlug: "alpha", Points: 100}}}
		got := buildScoreboardEntry(c, uuid.New(), items, false, time.Time{})
		expected, runtime := best, int64(22)
		if format == FormatCSP {
			expected, runtime = last, 33
		}
		cell := got.Problems[0]
		if cell.SubmissionID == nil || *cell.SubmissionID != expected || cell.RuntimeMS != runtime || got.RuntimeMS != runtime || cell.Attempts != 3 {
			t.Fatalf("%s score/link/runtime mismatch: %+v", format, got)
		}
		frozen := buildScoreboardEntry(c, uuid.New(), items, true, start.Add(90*time.Second)).Problems[0]
		if !frozen.Frozen || frozen.SubmissionID == nil || *frozen.SubmissionID != first || frozen.RuntimeMS != 11 {
			t.Fatalf("freeze leaked selected result: %+v", frozen)
		}
	}
}

func TestContestPreservesProblemLabelCasingAndOrder(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-time.Minute), now.Add(time.Hour), func(in *ContestInput) {
		in.Problems = []ContestProblem{
			{Label: "tree", ProblemSlug: "p-tree", Points: 100},
			{Label: "Apple", ProblemSlug: "p-apple", Points: 100},
			{Label: "bag", ProblemSlug: "p-bag", Points: 100},
		}
	})
	want := []string{"tree", "Apple", "bag"}
	for i, w := range want {
		if f.contest.Problems[i].Label != w {
			t.Fatalf("problem[%d].Label = %q, want %q", i, f.contest.Problems[i].Label, w)
		}
	}
	if p, ok := f.service.ContestProblemByLabel(f.contest.ID, "TREE"); !ok || p.Label != "tree" {
		t.Fatalf("case-insensitive ContestProblemByLabel failed: %+v, %v", p, ok)
	}
	if p, _, err := f.service.ResolveSubmitTarget(f.userA, f.contest.ID, "apple", 0, now); err != nil || p.Label != "Apple" {
		t.Fatalf("case-insensitive ResolveSubmitTarget failed: %+v, %v", p, err)
	}
	// Reject case-colliding duplicate labels.
	_, err := f.service.CreateContest(f.owner, ContestInput{
		TeamID: f.team.ID, Name: "Dup", StartsAt: now, EndsAt: now.Add(time.Hour),
		Format: FormatFullyOpen,
		Problems: []ContestProblem{
			{Label: "tree", ProblemSlug: "p-1"},
			{Label: "TREE", ProblemSlug: "p-2"},
		},
	})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for case-colliding labels, got %v", err)
	}
}
