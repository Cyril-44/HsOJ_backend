package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	teamModel "hsoj/internal/team"
)

func TestVirtualContestSchedulingIsolationAndMainBankAccess(t *testing.T) {
	s := fixServer(t)
	owner, _ := fixUser(t, s, "virtual-owner@example.com")
	entrant, entrantToken := fixUser(t, s, "virtual-user@example.com")

	slug := "virtual-p1"
	testdata := seedProblemWithPublishedTestdata(t, s, owner, slug, true)
	caseIDs := []string{
		testdata.Groups[0].Cases[0].ID.String(),
		testdata.Groups[1].Cases[0].ID.String(),
	}

	// Ended 2-hour fully_open contest.
	baseStart := time.Now().UTC().Add(-4 * time.Hour)
	baseEnd := baseStart.Add(2 * time.Hour)
	endedContest, err := s.teamService.CreateContest(owner, teamModel.ContestInput{
		Name:                     "Ended Open Contest",
		StartsAt:                 baseStart,
		EndsAt:                   baseEnd,
		Format:                   teamModel.FormatFullyOpen,
		MaxSubmissionsPerProblem: 2,
		Problems: []teamModel.ContestProblem{
			{Label: "A", ProblemSlug: slug, Points: 100},
		},
		AuthorizedProblemIDs: contestProblemIDs(t, s, owner, slug),
		Grants: []teamModel.ContestGrant{{
			SubjectKind: "sitewide",
			Permission:  "view",
			Effect:      "allow",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Ongoing contest must reject virtual creation.
	ongoingContest, err := s.teamService.CreateContest(owner, teamModel.ContestInput{
		Name:                 "Running Contest",
		StartsAt:             time.Now().UTC().Add(-10 * time.Minute),
		EndsAt:               time.Now().UTC().Add(50 * time.Minute),
		Format:               teamModel.FormatFullyOpen,
		Problems:             []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}},
		AuthorizedProblemIDs: contestProblemIDs(t, s, owner, slug),
		Grants: []teamModel.ContestGrant{{
			SubjectKind: "sitewide",
			Permission:  "view",
			Effect:      "allow",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res := doJSON(t, s, http.MethodPost, "/contests/"+ongoingContest.ID.String()+"/virtual", entrantToken, `{}`)
	if res.Code != http.StatusConflict {
		t.Fatalf("expected 409 for non-ended contest, got %d (%s)", res.Code, res.Body.String())
	}

	// 1. Schedule virtual participation 30m in future.
	scheduledAt := time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)
	res = doJSON(t, s, http.MethodPost, "/contests/"+endedContest.ID.String()+"/virtual", entrantToken, `{"startsAt":"`+scheduledAt+`"}`)
	if res.Code != http.StatusCreated {
		t.Fatalf("schedule virtual failed: %d %s", res.Code, res.Body.String())
	}
	var vpEnv struct {
		Data teamModel.VirtualParticipationView `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &vpEnv); err != nil {
		t.Fatal(err)
	}
	if vpEnv.Data.Status != teamModel.VirtualStatusUpcoming {
		t.Fatalf("expected upcoming status, got %s", vpEnv.Data.Status)
	}

	// Duplicate active virtual for same contest is rejected.
	res = doJSON(t, s, http.MethodPost, "/contests/"+endedContest.ID.String()+"/virtual", entrantToken, `{}`)
	if res.Code != http.StatusConflict {
		t.Fatalf("expected 409 duplicate active virtual, got %d", res.Code)
	}

	// Upcoming virtual problem read is blocked (contest not running).
	res = doJSON(t, s, http.MethodGet, "/contests/"+endedContest.ID.String()+"/virtual/"+vpEnv.Data.ID.String()+"/problems/A", entrantToken, "")
	if res.Code != http.StatusForbidden {
		t.Fatalf("expected 403 while upcoming, got %d", res.Code)
	}

	// Reschedule upcoming -> +45m, then cancel, then start immediately.
	reschedAt := time.Now().UTC().Add(45 * time.Minute).Format(time.RFC3339)
	res = doJSON(t, s, http.MethodPatch, "/contests/"+endedContest.ID.String()+"/virtual/"+vpEnv.Data.ID.String(), entrantToken, `{"startsAt":"`+reschedAt+`"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("reschedule failed: %d %s", res.Code, res.Body.String())
	}
	res = doJSON(t, s, http.MethodPatch, "/contests/"+endedContest.ID.String()+"/virtual/"+vpEnv.Data.ID.String(), entrantToken, `{"cancel":true}`)
	if res.Code != http.StatusOK {
		t.Fatalf("cancel failed: %d %s", res.Code, res.Body.String())
	}

	// Start immediately.
	res = doJSON(t, s, http.MethodPost, "/contests/"+endedContest.ID.String()+"/virtual", entrantToken, `{}`)
	if res.Code != http.StatusCreated {
		t.Fatalf("immediate virtual failed: %d %s", res.Code, res.Body.String())
	}
	if err := json.Unmarshal(res.Body.Bytes(), &vpEnv); err != nil {
		t.Fatal(err)
	}
	virtualID := vpEnv.Data.ID

	// Personal active list contains it.
	res = doJSON(t, s, http.MethodGet, "/virtual-participations?status=active", entrantToken, "")
	if res.Code != http.StatusOK {
		t.Fatalf("list virtuals failed: %d %s", res.Code, res.Body.String())
	}
	var listEnv struct {
		Data struct {
			Items []teamModel.VirtualParticipationView `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &listEnv); err != nil {
		t.Fatal(err)
	}
	if len(listEnv.Data.Items) != 1 || listEnv.Data.Items[0].ID != virtualID || listEnv.Data.Items[0].Status != teamModel.VirtualStatusRunning {
		t.Fatalf("unexpected active virtual list: %+v", listEnv.Data.Items)
	}

	// Main problem bank and ordinary submissions MUST remain unrestricted during virtual contest!
	if s.teamService.HasActiveContestProblem(entrant, slug, time.Now().UTC()) {
		t.Fatal("HasActiveContestProblem must remain false during virtual participation")
	}
	ordinaryRes := doJSON(t, s, http.MethodGet, "/problems/"+slug, entrantToken, "")
	if ordinaryRes.Code != http.StatusOK {
		t.Fatalf("expected main problem bank access during virtual, got %d", ordinaryRes.Code)
	}

	// Submit twice via virtual contest (cap = 2 -> 3rd fails).
	submitAndJudgeForStats(
		t,
		s,
		"/contests/"+endedContest.ID.String()+"/virtual/"+virtualID.String()+"/submit",
		entrantToken,
		`{"problemLabel":"A","language":"cpp/17","source":"int main(){}"}`,
		caseIDs,
		2,
		"accepted",
		25,
		2048,
	)
	submitAndJudgeForStats(
		t,
		s,
		"/contests/"+endedContest.ID.String()+"/virtual/"+virtualID.String()+"/submit",
		entrantToken,
		`{"problemLabel":"A","language":"cpp/17","source":"int main(){return 0;}"}`,
		caseIDs,
		1,
		"wrong_answer",
		30,
		2048,
	)
	capRes := doJSON(t, s, http.MethodPost, "/contests/"+endedContest.ID.String()+"/virtual/"+virtualID.String()+"/submit", entrantToken, `{"problemLabel":"A","language":"cpp/17","source":"int main(){return 1;}"}`)
	if capRes.Code != http.StatusForbidden {
		t.Fatalf("expected submission cap 403 on 3rd virtual submission, got %d", capRes.Code)
	}

	// Virtual submissions must NOT leak into official scoreboard or official contest submissions.
	boardRes := doJSON(t, s, http.MethodGet, "/contests/"+endedContest.ID.String()+"/scoreboard", entrantToken, "")
	if boardRes.Code != http.StatusOK {
		t.Fatalf("official scoreboard failed: %d", boardRes.Code)
	}
	var officialBoard struct {
		Data teamModel.Scoreboard `json:"data"`
	}
	if err := json.Unmarshal(boardRes.Body.Bytes(), &officialBoard); err != nil {
		t.Fatal(err)
	}
	if len(officialBoard.Data.Entries) != 0 {
		t.Fatalf("virtual submissions leaked to official scoreboard: %+v", officialBoard.Data.Entries)
	}

	// Virtual scoreboard includes the virtual contestant with isVirtual=true.
	vBoardRes := doJSON(t, s, http.MethodGet, "/contests/"+endedContest.ID.String()+"/virtual/"+virtualID.String()+"/scoreboard", entrantToken, "")
	if vBoardRes.Code != http.StatusOK {
		t.Fatalf("virtual scoreboard failed: %d %s", vBoardRes.Code, vBoardRes.Body.String())
	}
	var vBoard struct {
		Data teamModel.Scoreboard `json:"data"`
	}
	if err := json.Unmarshal(vBoardRes.Body.Bytes(), &vBoard); err != nil {
		t.Fatal(err)
	}
	if len(vBoard.Data.Entries) != 1 || !vBoard.Data.Entries[0].IsVirtual || vBoard.Data.Entries[0].TotalScore != 100 {
		t.Fatalf("unexpected virtual scoreboard entries: %+v", vBoard.Data.Entries)
	}
}

func TestVirtualContestRealTimeReplayAndCSPHiding(t *testing.T) {
	baseStart := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	baseEnd := baseStart.Add(2 * time.Hour)

	actor := uuid.New()
	racerA := uuid.New()
	racerB := uuid.New()
	ids := newMemoryIdentitySourceForVirtual(map[uuid.UUID]string{
		actor:  "VirtualHero",
		racerA: "OfficialEarly",
		racerB: "OfficialLate",
	})
	svc := teamModel.NewService(ids)
	feed := &memoryVirtualFeed{
		official: []teamModel.ContestSubmission{
			{ID: uuid.New(), UserID: racerA, ProblemSlug: "p-a", CreatedAt: baseStart.Add(10 * time.Minute), Status: "done", Verdict: "accepted", VerdictCode: "accepted", Score: 100},
			{ID: uuid.New(), UserID: racerB, ProblemSlug: "p-a", CreatedAt: baseStart.Add(40 * time.Minute), Status: "done", Verdict: "accepted", VerdictCode: "accepted", Score: 100},
			// Actor also took the real contest officially earlier!
			{ID: uuid.New(), UserID: actor, ProblemSlug: "p-a", CreatedAt: baseStart.Add(5 * time.Minute), Status: "done", Verdict: "wrong_answer", VerdictCode: "wrong_answer", Score: 40},
		},
		virtual: []teamModel.ContestSubmission{},
	}
	svc.SetSubmissionSource(feed)

	openContest, err := svc.CreateContest(uuid.Nil, teamModel.ContestInput{
		Name:     "Replay Open",
		StartsAt: baseStart,
		EndsAt:   baseEnd,
		Format:   teamModel.FormatFullyOpen,
		Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: "p-a", Points: 100}},
		Grants:   []teamModel.ContestGrant{{SubjectKind: "sitewide", Permission: "view", Effect: "allow"}},
	})
	if err != nil {
		// CreateContest needs admin or PermContestCreate when actor == uuid.Nil
		admin := uuid.New()
		ids.admins[admin] = true
		openContest, err = svc.CreateContest(admin, teamModel.ContestInput{
			Name:     "Replay Open",
			StartsAt: baseStart,
			EndsAt:   baseEnd,
			Format:   teamModel.FormatFullyOpen,
			Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: "p-a", Points: 100}},
			Grants:   []teamModel.ContestGrant{{SubjectKind: "sitewide", Permission: "view", Effect: "allow"}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	vStart := baseEnd.Add(3 * time.Hour)
	vp, err := svc.CreateVirtualParticipation(actor, openContest.ID, &vStart, vStart)
	if err != nil {
		t.Fatal(err)
	}

	// Virtual contestant solves A at +20m.
	feed.virtual = append(feed.virtual, teamModel.ContestSubmission{
		ID: uuid.New(), UserID: actor, ProblemSlug: "p-a", CreatedAt: vStart.Add(20 * time.Minute),
		Status: "done", Verdict: "accepted", VerdictCode: "accepted", Score: 100,
	})

	// At t = vStart + 25m: OfficialEarly (10m) & Actor official (5m) & Actor virtual (20m) are visible, OfficialLate (40m) is NOT visible yet!
	board25, err := svc.VirtualScoreboard(actor, openContest.ID, vp.ID, vStart.Add(25*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(board25.Entries) != 3 {
		t.Fatalf("expected 3 entries at +25m (official 2 + virtual 1), got %d: %+v", len(board25.Entries), board25.Entries)
	}
	for _, e := range board25.Entries {
		if e.UserID == racerB {
			t.Fatalf("OfficialLate at 40m should not appear at +25m")
		}
	}

	// At t = vStart + 50m: OfficialLate (40m) now appears live on the board!
	board50, err := svc.VirtualScoreboard(actor, openContest.ID, vp.ID, vStart.Add(50*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(board50.Entries) != 4 {
		t.Fatalf("expected 4 entries at +50m, got %d", len(board50.Entries))
	}

	// CSP hidden scoreboard stays hidden during running virtual, opens after virtual ends.
	admin := uuid.New()
	ids.admins[admin] = true
	cspContest, err := svc.CreateContest(admin, teamModel.ContestInput{
		Name:     "CSP Hidden",
		StartsAt: baseStart,
		EndsAt:   baseEnd,
		Format:   teamModel.FormatCSP,
		Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: "p-a", Points: 100}},
		Grants:   []teamModel.ContestGrant{{SubjectKind: "sitewide", Permission: "view", Effect: "allow"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cspVP, err := svc.CreateVirtualParticipation(actor, cspContest.ID, &vStart, vStart)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VirtualScoreboard(actor, cspContest.ID, cspVP.ID, vStart.Add(30*time.Minute)); err != teamModel.ErrScoreboardHidden {
		t.Fatalf("expected ErrScoreboardHidden while virtual CSP running, got %v", err)
	}
	_, results, _, _, _ := svc.VirtualContestSubmissionAccess(actor, cspContest.ID, cspVP.ID, vStart.Add(30*time.Minute))
	if results {
		t.Fatal("expected CSP results hidden during running virtual")
	}
	_, resultsAfter, _, _, _ := svc.VirtualContestSubmissionAccess(actor, cspContest.ID, cspVP.ID, vStart.Add(2*time.Hour+time.Minute))
	if !resultsAfter {
		t.Fatal("expected CSP results visible after virtual ends")
	}
}

type memoryVirtualFeed struct {
	official []teamModel.ContestSubmission
	virtual  []teamModel.ContestSubmission
}

func (f *memoryVirtualFeed) ContestSubmissions(_ uuid.UUID) []teamModel.ContestSubmission {
	return append([]teamModel.ContestSubmission(nil), f.official...)
}

func (f *memoryVirtualFeed) VirtualContestSubmissions(_, _ uuid.UUID) []teamModel.ContestSubmission {
	return append([]teamModel.ContestSubmission(nil), f.virtual...)
}

type memoryIdentitySourceForVirtual struct {
	users  map[uuid.UUID]string
	admins map[uuid.UUID]bool
}

func newMemoryIdentitySourceForVirtual(users map[uuid.UUID]string) *memoryIdentitySourceForVirtual {
	return &memoryIdentitySourceForVirtual{users: users, admins: map[uuid.UUID]bool{}}
}

func (m *memoryIdentitySourceForVirtual) IsAdmin(id uuid.UUID) bool { return m.admins[id] }
func (m *memoryIdentitySourceForVirtual) IsActiveUser(id uuid.UUID) bool {
	return m.users[id] != "" || m.admins[id]
}
func (m *memoryIdentitySourceForVirtual) DisplayName(id uuid.UUID) string {
	return m.users[id]
}

// Keep unused judge import check satisfied if needed.
var _ = judge.ErrInvalidSubmission
