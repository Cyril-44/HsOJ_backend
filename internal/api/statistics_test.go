package api

import (
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func seedProblemWithPublishedTestdata(t *testing.T, s *Server, owner uuid.UUID, slug string, sitewideView bool) problem.TestDataRevision {
	t.Helper()
	grants := []problem.GrantInput{}
	if sitewideView {
		grants = append(grants, problem.GrantInput{
			Subject:    problem.SubjectSitewide,
			Permission: problem.PermissionView,
			Effect:     problem.EffectAllow,
		})
	}
	created, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		Slug: slug,
		Branches: []problem.LocalizedContent{{
			Branch:        "Default",
			Language:      "zh-CN",
			Title:         "Stats " + slug,
			StatementMode: "markdown",
			Statement:     "Statement",
		}},
		TypeCode: "traditional",
		Languages: []problem.ProblemLanguage{
			{Language: "cpp", Version: "17"},
			{Language: "cpp", Version: "20"},
			{Language: "python", Version: "3"},
		},
		Grants:        grants,
		TimeLimitMS:   1000,
		MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, owner, slug, created.CurrentRevision.ID, "publish statement"); err != nil {
		t.Fatal(err)
	}
	return publishTestdataFixture(t, s, owner, slug, "traditional", []problem.DraftGroup{
		{
			Name:        "g1",
			ScoringType: "sum",
			Score:       40,
			Cases: []problem.DraftCase{{
				Type:           "traditional",
				Input:          problem.Asset{Text: "1"},
				ExpectedOutput: problem.Asset{Text: "2"},
			}},
		},
		{
			Name:        "g2",
			ScoringType: "sum",
			Score:       60,
			Cases: []problem.DraftCase{{
				Type:           "traditional",
				Input:          problem.Asset{Text: "2"},
				ExpectedOutput: problem.Asset{Text: "3"},
			}},
		},
	})
}

func submitAndJudgeForStats(
	t *testing.T,
	s *Server,
	route, token, payload string,
	caseIDs []string,
	passCases int,
	verdict string,
	timeMS int64,
	memoryKB int64,
) {
	t.Helper()
	res := doJSON(t, s, http.MethodPost, route, token, payload)
	if res.Code != http.StatusAccepted {
		t.Fatalf("submit %s: %d %s", route, res.Code, res.Body.String())
	}
	var sub struct {
		Data struct {
			CurrentRevision struct {
				JobID string `json:"jobId"`
				RunID string `json:"runId"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &sub); err != nil {
		t.Fatal(err)
	}
	cases := make([]judge.CaseResult, len(caseIDs))
	for i, cid := range caseIDs {
		v := "wrong_answer"
		sc := 0.0
		if i < passCases {
			v = "accepted"
			sc = 100
		}
		cases[i] = judge.CaseResult{
			JobID:   sub.Data.CurrentRevision.JobID,
			RunID:   sub.Data.CurrentRevision.RunID,
			CaseID:  cid,
			CaseNo:  i + 1,
			Verdict: v,
			Score:   sc,
		}
	}
	if err := s.judgeService.ApplyResult(judge.JobResult{
		JobID:        sub.Data.CurrentRevision.JobID,
		RunID:        sub.Data.CurrentRevision.RunID,
		Attempt:      1,
		Verdict:      verdict,
		CaseCount:    len(caseIDs),
		TotalTimeMS:  timeMS,
		PeakMemoryKB: memoryKB,
		CaseResults:  cases,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProblemStatisticsEndpointAndIsolation(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "stats-owner@example.com")
	u1, u1Token := fixUser(t, s, "stats-u1@example.com")
	u2, u2Token := fixUser(t, s, "stats-u2@example.com")
	_, strangerToken := fixUser(t, s, "stats-stranger@example.com")

	slug := "stats-demo"
	testdata := seedProblemWithPublishedTestdata(t, s, owner, slug, true)
	caseIDs := []string{
		testdata.Groups[0].Cases[0].ID.String(),
		testdata.Groups[1].Cases[0].ID.String(),
	}

	if res := doJSON(t, s, http.MethodGet, "/problems/"+slug+"/statistics", ownerToken, ""); res.Code != http.StatusOK {
		t.Fatalf("empty stats GET=%d %s", res.Code, res.Body.String())
	}

	// u1 submits 40 (1/2 cases) in python/3, then 100 (2/2 cases) in cpp/17.
	submitAndJudgeForStats(t, s, "/submissions", u1Token, `{"problemSlug":"stats-demo","language":"python/3","source":"print(1)"}`, caseIDs, 1, "wrong_answer", 120, 4096)
	submitAndJudgeForStats(t, s, "/submissions", u1Token, `{"problemSlug":"stats-demo","language":"cpp/17","source":"int main(){}"}`, caseIDs, 2, "accepted", 20, 2048)
	// u2 submits 0 (0/2 cases) in cpp/17.
	submitAndJudgeForStats(t, s, "/submissions", u2Token, `{"problemSlug":"stats-demo","language":"cpp/17","source":"int main(){}"}`, caseIDs, 0, "wrong_answer", 5, 512)

	// Contest submission must NOT leak into standalone problem statistics.
	team, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{
		Name: "Iso Team", IsPublic: true, JoinType: teamModel.JoinOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, uid := range []uuid.UUID{u1, u2} {
		if _, err := s.teamService.JoinByUUID(uid, team.ID, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	contest, err := s.teamService.CreateContest(owner, teamModel.ContestInput{
		TeamID:   team.ID,
		Name:     "Isolated Contest",
		StartsAt: now.Add(-time.Hour),
		EndsAt:   now.Add(time.Hour),
		Format:   teamModel.FormatFullyOpen,
		Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	submitAndJudgeForStats(t, s, "/contests/"+contest.ID.String()+"/submit", u2Token, `{"problemLabel":"A","language":"cpp/17","source":"int main(){}"}`, caseIDs, 2, "accepted", 10, 1024)

	// Private problem rejects unauthorized caller with 404.
	privateSlug := "stats-private"
	seedProblemWithPublishedTestdata(t, s, owner, privateSlug, false)
	if deny := doJSON(t, s, http.MethodGet, "/problems/"+privateSlug+"/statistics", strangerToken, ""); deny.Code != http.StatusNotFound {
		t.Fatalf("private problem stats status=%d want 404", deny.Code)
	}

	res := doJSON(t, s, http.MethodGet, "/problems/"+slug+"/statistics", ownerToken, "")
	if res.Code != http.StatusOK {
		t.Fatalf("stats GET=%d %s", res.Code, res.Body.String())
	}
	var env struct {
		Data judge.ProblemStatistics `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	got := env.Data
	if got.Summary.SubmissionCount != 3 || got.Summary.AcceptedCount != 1 {
		t.Fatalf("unexpected submission counts: %+v", got.Summary)
	}
	if got.Summary.AttemptedUsers != 2 || got.Summary.SolvedUsers != 1 {
		t.Fatalf("unexpected user counts: %+v", got.Summary)
	}
	if got.Summary.MedianScore != 40 || math.Abs(got.Summary.AverageScore-46.67) > 0.01 {
		t.Fatalf("unexpected scores summary: %+v", got.Summary)
	}
	if len(got.ScoreBuckets) != 12 {
		t.Fatalf("scoreBuckets len=%d want 12", len(got.ScoreBuckets))
	}
	if got.ScoreBuckets[0].SubmissionCount != 1 || got.ScoreBuckets[0].UserBestCount != 1 {
		t.Fatalf("0%% bucket=%+v", got.ScoreBuckets[0])
	}
	if got.ScoreBuckets[5].Key != "40-49" || got.ScoreBuckets[5].SubmissionCount != 1 || got.ScoreBuckets[5].UserBestCount != 0 {
		t.Fatalf("40-49%% bucket=%+v", got.ScoreBuckets[5])
	}
	if got.ScoreBuckets[11].Key != "100" || got.ScoreBuckets[11].SubmissionCount != 1 || got.ScoreBuckets[11].UserBestCount != 1 {
		t.Fatalf("100%% bucket=%+v", got.ScoreBuckets[11])
	}
	if len(got.Languages) != 2 || got.Languages[0].Language != "cpp/17" || got.Languages[0].SubmissionCount != 2 {
		t.Fatalf("languages=%+v", got.Languages)
	}
	if got.AcceptedRuntime.Count != 1 || got.AcceptedRuntime.Median != 20 || got.AcceptedMemory.Median != 2048 {
		t.Fatalf("runtime=%+v memory=%+v", got.AcceptedRuntime, got.AcceptedMemory)
	}
}

func TestContestStatisticsOfficialPrefixSuffixAndVisibility(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "cstats-owner@example.com")
	u1, u1Token := fixUser(t, s, "cstats-u1@example.com")
	u2, u2Token := fixUser(t, s, "cstats-u2@example.com")
	u3, u3Token := fixUser(t, s, "cstats-u3@example.com")

	team, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{
		Name: "Stats Team", IsPublic: true, JoinType: teamModel.JoinOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, uid := range []uuid.UUID{u1, u2, u3} {
		if _, err := s.teamService.JoinByUUID(uid, team.ID, "", ""); err != nil {
			t.Fatal(err)
		}
	}

	td1 := seedProblemWithPublishedTestdata(t, s, owner, "cstats-p1", true)
	td2 := seedProblemWithPublishedTestdata(t, s, owner, "cstats-p2", true)
	c1 := []string{td1.Groups[0].Cases[0].ID.String(), td1.Groups[1].Cases[0].ID.String()}
	c2 := []string{td2.Groups[0].Cases[0].ID.String(), td2.Groups[1].Cases[0].ID.String()}

	now := time.Now().UTC()
	contest, err := s.teamService.CreateContest(owner, teamModel.ContestInput{
		TeamID:   team.ID,
		Name:     "Stats Open Contest",
		StartsAt: now.Add(-time.Hour),
		EndsAt:   now.Add(time.Hour),
		Format:   teamModel.FormatFullyOpen,
		Problems: []teamModel.ContestProblem{
			{Label: "A", ProblemSlug: "cstats-p1", Points: 100},
			{Label: "B", ProblemSlug: "cstats-p2", Points: 100},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	baseRoute := "/contests/" + contest.ID.String() + "/submit"
	// u1: 100 + 40 = 140
	// u2: 100 + 100 = 200
	// u3: 40 + 0 = 40
	submitAndJudgeForStats(t, s, baseRoute, u1Token, `{"problemLabel":"A","language":"cpp/17","source":"int main(){}"}`, c1, 2, "accepted", 15, 1024)
	submitAndJudgeForStats(t, s, baseRoute, u1Token, `{"problemLabel":"B","language":"python/3","source":"print(1)"}`, c2, 1, "wrong_answer", 15, 1024)
	submitAndJudgeForStats(t, s, baseRoute, u2Token, `{"problemLabel":"A","language":"cpp/20","source":"int main(){}"}`, c1, 2, "accepted", 15, 1024)
	submitAndJudgeForStats(t, s, baseRoute, u2Token, `{"problemLabel":"B","language":"cpp/20","source":"int main(){}"}`, c2, 2, "accepted", 15, 1024)
	submitAndJudgeForStats(t, s, baseRoute, u3Token, `{"problemLabel":"A","language":"cpp/17","source":"int main(){}"}`, c1, 1, "wrong_answer", 15, 1024)

	res := doJSON(t, s, http.MethodGet, "/contests/"+contest.ID.String()+"/statistics", ownerToken, "")
	if res.Code != http.StatusOK {
		t.Fatalf("contest stats GET=%d %s", res.Code, res.Body.String())
	}
	var env struct {
		Data ContestStatistics `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	st := env.Data
	if st.Source != "official" || st.Summary.ContestantCount != 3 || st.Summary.MaxTotalScore != 200 {
		t.Fatalf("summary=%+v source=%s", st.Summary, st.Source)
	}
	if st.Summary.HighestScore != 200 || st.Summary.LowestScore != 40 || st.Summary.MedianScore != 140 {
		t.Fatalf("stats scores=%+v", st.Summary)
	}
	if len(st.TotalPrefixSuffix) != 3 {
		t.Fatalf("totalPrefixSuffix=%+v", st.TotalPrefixSuffix)
	}
	if st.TotalPrefixSuffix[0].Score != 40 || st.TotalPrefixSuffix[0].PrefixCount != 1 || st.TotalPrefixSuffix[0].SuffixCount != 3 {
		t.Fatalf("pt0=%+v", st.TotalPrefixSuffix[0])
	}
	if st.TotalPrefixSuffix[1].Score != 140 || st.TotalPrefixSuffix[1].PrefixCount != 2 || st.TotalPrefixSuffix[1].SuffixCount != 2 {
		t.Fatalf("pt1=%+v", st.TotalPrefixSuffix[1])
	}
	if st.TotalPrefixSuffix[2].Score != 200 || st.TotalPrefixSuffix[2].PrefixCount != 3 || st.TotalPrefixSuffix[2].SuffixCount != 1 {
		t.Fatalf("pt2=%+v", st.TotalPrefixSuffix[2])
	}
	for _, pt := range st.TotalPrefixSuffix {
		if pt.PrefixCount+pt.SuffixCount-pt.Count != st.Summary.ContestantCount {
			t.Fatalf("prefix/suffix invariant broken on %+v", pt)
		}
	}
	if len(st.Problems) != 2 || st.Problems[0].Label != "A" || st.Problems[0].SolvedCount != 2 || st.Problems[1].SolvedCount != 1 {
		t.Fatalf("problems=%+v", st.Problems)
	}
	if len(st.Languages) != 3 {
		t.Fatalf("languages=%+v", st.Languages)
	}

	// CSP contest in progress hides statistics from regular participant with 403 scoreboard_hidden, while manager still sees them.
	csp, err := s.teamService.CreateContest(owner, teamModel.ContestInput{
		TeamID:   team.ID,
		Name:     "Stats CSP",
		StartsAt: now.Add(-time.Hour),
		EndsAt:   now.Add(time.Hour),
		Format:   teamModel.FormatCSP,
		Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: "cstats-p1", Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	hiddenRes := doJSON(t, s, http.MethodGet, "/contests/"+csp.ID.String()+"/statistics", u2Token, "")
	if hiddenRes.Code != http.StatusForbidden {
		t.Fatalf("CSP participant stats status=%d want 403", hiddenRes.Code)
	}
	if mgrRes := doJSON(t, s, http.MethodGet, "/contests/"+csp.ID.String()+"/statistics", ownerToken, ""); mgrRes.Code != http.StatusOK {
		t.Fatalf("CSP manager stats status=%d want 200", mgrRes.Code)
	}
}

func TestBuildBatchStatisticsInputsAndPrefixSuffix(t *testing.T) {
	contest := teamModel.Contest{
		ID:     uuid.New(),
		Name:   "Batch Stats Contest",
		Format: teamModel.FormatNOI,
		Problems: []teamModel.ContestProblem{
			{Label: "A", ProblemSlug: "p-a", Points: 100},
			{Label: "B", ProblemSlug: "p-b", Points: 100},
		},
	}
	entries := []judge.ContestBatchEntryResult{
		{Contestant: "Alice", Label: "A", Status: "done", Verdict: "accepted", Score: 100, MaxScore: 100},
		{Contestant: "Alice", Label: "B", Status: "done", Verdict: "wrong_answer", Score: 60, MaxScore: 100},
		{Contestant: "Bob", Label: "A", Status: "done", Verdict: "accepted", Score: 100, MaxScore: 100},
		{Contestant: "Bob", Label: "B", Status: "done", Verdict: "accepted", Score: 100, MaxScore: 100},
		{Contestant: "Carol", Label: "A", Status: "done", Verdict: "wrong_answer", Score: 60, MaxScore: 100},
	}
	batch := judge.ContestBatchView{
		ID:               uuid.New(),
		ContestID:        contest.ID,
		Status:           "done",
		TotalContestants: 3,
		TotalSolutions:   5,
		TotalProblems:    2,
	}
	meta, rows := buildBatchStatisticsInputs(contest, entries)
	st := buildContestStatistics(contest, "batch", &batch, nil, meta, rows, nil)
	if st.Summary.ContestantCount != 3 || st.Summary.FullScoreCount != 1 {
		t.Fatalf("batch summary=%+v", st.Summary)
	}
	if len(st.Contestants) != 3 || st.Contestants[0].DisplayName != "Bob" || st.Contestants[0].Rank != 1 || st.Contestants[0].TotalScore != 200 {
		t.Fatalf("top contestant=%+v", st.Contestants[0])
	}
	if st.Contestants[1].DisplayName != "Alice" || st.Contestants[1].Rank != 2 || st.Contestants[2].TotalScore != 60 {
		t.Fatalf("remaining rows=%+v", st.Contestants)
	}
	if st.Problems[1].SubmittedCount != 2 || st.Problems[1].SolvedCount != 1 || st.Problems[1].PrefixSuffix[0].Score != 0 {
		t.Fatalf("problem B stats=%+v", st.Problems[1])
	}
	for _, b := range st.TotalBuckets {
		if b.PrefixCount+b.SuffixCount-b.Count != st.Summary.ContestantCount {
			t.Fatalf("bucket invariant broken: %+v", b)
		}
	}
}
