package team

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestContestPenaltyModesAndIndependentProblems(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-time.Hour), now.Add(time.Hour), func(input *ContestInput) {
		input.PenaltyMode, input.PenaltyMinutes = "submission_lock", 10
	})
	finished := now.Add(-2 * time.Minute)
	f.feed.byContest[f.contest.ID] = []ContestSubmission{{UserID: f.userA, ProblemSlug: "alpha", Status: "done", VerdictCode: "wrong_answer", CreatedAt: now.Add(-20 * time.Minute), FinishedAt: &finished}}
	var penalty *ContestPenaltyError
	if err := f.service.CheckContestSubmission(f.userA, f.contest.ID, "alpha", now); !errors.As(err, &penalty) || !penalty.Until.Equal(finished.Add(10*time.Minute)) {
		t.Fatalf("real penalty did not use judging completion: %v", err)
	}
	for _, tc := range []struct {
		actor uuid.UUID
		slug  string
		at    time.Time
	}{{f.userA, "beta", now}, {f.userB, "alpha", now}, {f.userA, "alpha", finished.Add(10 * time.Minute)}} {
		if err := f.service.CheckContestSubmission(tc.actor, f.contest.ID, tc.slug, tc.at); err != nil {
			t.Fatalf("unrelated/expired lock: %v", err)
		}
	}
	for _, code := range []string{"compile_error", "system_error", "uke", "pending"} {
		f.feed.byContest[f.contest.ID][0].VerdictCode = code
		if err := f.service.CheckContestSubmission(f.userA, f.contest.ID, "alpha", now); err != nil {
			t.Fatalf("%s created a penalty: %v", code, err)
		}
	}
	f.feed.byContest[f.contest.ID][0].VerdictCode = "wrong_answer"
	mode := "score"
	if _, err := f.service.UpdateContest(f.owner, f.contest.ID, ContestUpdate{PenaltyMode: &mode, Reason: "switch penalty mode"}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.CheckContestSubmission(f.userA, f.contest.ID, "alpha", now); err != nil {
		t.Fatal("fake penalties must not lock submission", err)
	}
}

func TestContestEditsAreAtomicAndRespectManagement(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now.Add(-time.Hour), now.Add(time.Hour), nil)
	name := "changed"
	badEnd := now.Add(-2 * time.Hour)
	if _, err := f.service.UpdateContest(f.owner, f.contest.ID, ContestUpdate{Name: &name, EndsAt: &badEnd, Reason: "invalid"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatal(err)
	}
	unchanged, _ := f.service.Contest(f.contest.ID)
	if unchanged.Name != f.contest.Name || !unchanged.EndsAt.Equal(f.contest.EndsAt) {
		t.Fatal("failed edit partially mutated rules")
	}
	if _, err := f.service.UpdateContest(f.userA, f.contest.ID, ContestUpdate{Name: &name, Reason: "not a manager"}); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	intro, zero := "# Updated introduction", 0
	problems := []ContestProblem{{Label: "C", ProblemSlug: "gamma", Points: 200}}
	updated, err := f.service.UpdateContest(f.owner, f.contest.ID, ContestUpdate{Name: &name, Description: &intro, FreezeMinutes: &zero, PenaltyMinutes: &zero, Problems: &problems, Reason: "edit contest"})
	if err != nil || updated.ID != f.contest.ID || updated.Description != intro || updated.Problems[0].Label != "C" || updated.PenaltyMinutes != 0 || updated.FreezeMinutes != 0 {
		t.Fatalf("edit: %+v %v", updated, err)
	}
	if _, err := f.service.Scoreboard(f.owner, f.contest.ID, now); err != nil {
		t.Fatal("manager lost scoreboard access after edit", err)
	}
}

func TestContestConfigVersionTracksOnlyChanges(t *testing.T) {
	now := time.Now().UTC()
	f := newContestFixture(t, FormatFullyOpen, now, now.Add(time.Hour), nil)
	name := f.contest.Name
	unchanged, err := f.service.UpdateContest(f.owner, f.contest.ID, ContestUpdate{ExpectedRevision: 1, Name: &name, Reason: "no-op"})
	if err != nil || unchanged.ConfigRevision != 1 {
		t.Fatalf("no-op config update should retain revision 1: %+v err=%v", unchanged, err)
	}
	name = "Renamed"
	updated, err := f.service.UpdateContest(f.owner, f.contest.ID, ContestUpdate{ExpectedRevision: 1, Name: &name, Reason: "rename"})
	if err != nil || updated.ConfigRevision != 2 {
		t.Fatalf("changed config should append revision 2: %+v err=%v", updated, err)
	}
	name = "stale"
	if _, err = f.service.UpdateContest(f.owner, f.contest.ID, ContestUpdate{ExpectedRevision: 1, Name: &name, Reason: "stale"}); !errors.Is(err, ErrContestConfigConflict) {
		t.Fatalf("stale config update = %v, want conflict", err)
	}
}

func TestFakePenaltyOnlyAddsRankingTime(t *testing.T) {
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	c := Contest{Format: FormatACM, StartsAt: start, PenaltyMinutes: 20, PenaltyMode: "score", Problems: []ContestProblem{{Label: "A", ProblemSlug: "alpha"}}}
	items := []ContestSubmission{{ProblemSlug: "alpha", Status: "failed", Verdict: "compile_error", CreatedAt: start.Add(time.Minute)}, {ProblemSlug: "alpha", Status: "done", Verdict: "wrong_answer", CreatedAt: start.Add(2 * time.Minute)}, {ProblemSlug: "alpha", Status: "done", Verdict: "accepted", CreatedAt: start.Add(3 * time.Minute)}}
	if got := buildScoreboardEntry(c, uuid.New(), items, false, time.Time{}); got.PenaltyMinutes != 23 {
		t.Fatalf("fake penalty or compiler exclusion: %+v", got)
	}
	c.PenaltyMode = "submission_lock"
	if got := buildScoreboardEntry(c, uuid.New(), items, false, time.Time{}); got.PenaltyMinutes != 3 {
		t.Fatalf("real penalty counted twice: %+v", got)
	}
}

func TestScoreboardAccessFollowsFormatAndManagement(t *testing.T) {
	now := time.Now().UTC()
	for _, format := range []ContestFormat{FormatFullyOpen, FormatCSP, FormatNOI, FormatACM, FormatCF} {
		t.Run(string(format), func(t *testing.T) {
			f := newContestFixture(t, format, now.Add(-time.Hour), now.Add(time.Hour), func(input *ContestInput) { input.MaxSubmissionsPerProblem = 3 })
			identities := f.service.identities.(*fakeIdentities)
			admin := identities.add("platform-board-admin")
			identities.admins[admin] = true
			if _, err := f.service.BatchContestGrants(f.owner, f.contest.ID, ContestACLChange{ExpectedRevision: 1, Subjects: []ContestGrantSubject{{Kind: "user", ID: f.userA}}, Permissions: []string{"edit"}, Effect: "allow", Reason: "designate editor"}); err != nil {
				t.Fatal(err)
			}
			f.feed.byContest[f.contest.ID] = []ContestSubmission{{UserID: f.userB, ProblemSlug: "alpha", CreatedAt: now.Add(-time.Minute), Status: "done", Verdict: "accepted", Score: 100}}
			for _, actor := range []uuid.UUID{f.owner, f.userA, admin} {
				access, err := f.service.ContestAccess(actor, f.contest.ID, now)
				if err != nil || !access.Manage || !access.Scoreboard {
					t.Fatalf("manager access: %+v %v", access, err)
				}
				board, err := f.service.Scoreboard(actor, f.contest.ID, now)
				if err != nil || len(board.Entries) != 1 || board.Entries[0].TotalScore != 100 {
					t.Fatalf("manager board: %+v %v", board, err)
				}
				if format == FormatCSP {
					_, results, _, _, _ := f.service.ContestSubmissionAccess(actor, f.contest.ID, now)
					if !results {
						t.Fatal("contest editors must see complete judgment results")
					}
				}
			}
			access, err := f.service.ContestAccess(f.userB, f.contest.ID, now)
			hidden := format == FormatCSP || format == FormatNOI
			if err != nil || access.Scoreboard == hidden {
				t.Fatalf("participant access: %+v %v", access, err)
			}
			_, err = f.service.Scoreboard(f.userB, f.contest.ID, now)
			if hidden && !errors.Is(err, ErrScoreboardHidden) || !hidden && err != nil {
				t.Fatalf("participant board: %v", err)
			}
			after := now.Add(2 * time.Hour)
			if access, err := f.service.ContestAccess(f.userB, f.contest.ID, after); err != nil || !access.Scoreboard {
				t.Fatalf("post-contest access: %+v %v", access, err)
			}
			if _, err := f.service.Scoreboard(f.userB, f.contest.ID, after); err != nil {
				t.Fatal(err)
			}
		})
	}
}
