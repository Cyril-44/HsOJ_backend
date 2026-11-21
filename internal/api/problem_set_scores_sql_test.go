package api

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func TestSQLProblemSetScores(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "set-scores-a", JWTRefreshSecret: "set-scores-r"})
	closeFixture(t, s)
	owner, _ := fixUser(t, s, uuid.NewString()+"@example.test")
	member, memberToken := fixUser(t, s, uuid.NewString()+"@example.test")
	departed, _ := fixUser(t, s, uuid.NewString()+"@example.test")
	_, outsiderToken := fixUser(t, s, uuid.NewString()+"@example.test")
	admin, adminToken := fixUser(t, s, uuid.NewString()+"@example.test")
	if _, err := s.stateStore.DB.Exec(`UPDATE auth.users SET role='admin' WHERE id=$1`, admin); err != nil {
		t.Fatal(err)
	}
	team, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{Name: "score fixture", JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.teamService.JoinByUUID(member, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = s.teamService.JoinByUUID(departed, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = s.stateStore.DB.Exec(`UPDATE team.members SET deleted_at=now() WHERE parent_id=$1 AND id=$2`, team.ID.String(), departed.String()); err != nil {
		t.Fatal(err)
	}
	p1, err := s.problemService.CreateProblem(owner, problem.ProblemInput{Slug: "set-score-a-" + uuid.NewString()[:8], Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "A"}}, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144, Grants: testProblemGrants(true, uuid.Nil)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = publishStatement(s.problemService, owner, p1.Problem.Slug, p1.Problem.CurrentRevisionID, "publish fixture"); err != nil {
		t.Fatal(err)
	}
	p2, err := s.problemService.CreateProblem(owner, problem.ProblemInput{Slug: "set-score-b-" + uuid.NewString()[:8], Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "B"}}, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144, Grants: testProblemGrants(true, uuid.Nil)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = publishStatement(s.problemService, owner, p2.Problem.Slug, p2.Problem.CurrentRevisionID, "publish fixture"); err != nil {
		t.Fatal(err)
	}
	setID := uuid.New()
	now := time.Now().UTC()
	setTx, err := s.stateStore.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = setTx.ExecContext(t.Context(), `INSERT INTO problem.sets(id,team_id,current_version,created_at,updated_at) VALUES($1,$2,1,$3,$3)`, setID, team.ID.String(), now); err == nil {
		_, err = setTx.ExecContext(t.Context(), `INSERT INTO problem.set_revisions(set_id,version,name,description,is_public,created_by,created_at) VALUES($1,1,'Scores','',false,$2,$3)`, setID, owner, now)
	}
	if err != nil {
		_ = setTx.Rollback()
		t.Fatal(err)
	}
	if err = setTx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i, pid := range []uuid.UUID{p1.Problem.ID, p2.Problem.ID} {
		if _, err = s.stateStore.DB.Exec(`INSERT INTO problem.set_revision_entries(set_id,version,ordinal,problem_id) VALUES($1,1,$2,$3)`, setID, i, pid); err != nil {
			t.Fatal(err)
		}
	}
	insertResult := func(problemID uuid.UUID, score float64, contest, temp bool) {
		t.Helper()
		sid, rid := uuid.New(), uuid.New()
		submission := map[string]any{"id": sid, "userId": member, "problemId": problemID, "contestId": uuid.Nil, "temporary": temp}
		if contest {
			submission["contestId"] = uuid.New()
		}
		data, _ := json.Marshal(map[string]any{"submission": submission})
		if _, e := s.stateStore.DB.Exec(`INSERT INTO judge.submissions(parent_id,id,data,updated_at)VALUES('',$1,$2,now())`, sid.String(), data); e != nil {
			t.Fatal(e)
		}
		revision, _ := json.Marshal(map[string]any{"revision": map[string]any{"id": rid, "status": "done", "score": score, "verdictCode": "accepted"}})
		if _, e := s.stateStore.DB.Exec(`INSERT INTO judge.revisions(parent_id,id,data,updated_at)VALUES($1,$2,$3,now())`, sid.String(), rid.String(), revision); e != nil {
			t.Fatal(e)
		}
	}
	insertResult(p1.Problem.ID, 80, false, false)
	insertResult(p1.Problem.ID, 35, false, false)
	insertResult(p1.Problem.ID, 99, true, false)
	insertResult(p1.Problem.ID, 98, false, true)
	insertResult(p2.Problem.ID, 0, false, false)
	// Force the route to share its sole pool connection with the complete read transaction.
	s.stateStore.DB.SetMaxOpenConns(1)
	response := doJSON(t, s, "GET", fmt.Sprintf("/problem-sets/%s/scores", setID), memberToken, "")
	if response.Code != 200 {
		t.Fatalf("scores: %d %s", response.Code, response.Body.String())
	}
	var envelope struct {
		Data struct {
			Items []struct {
				UserID uuid.UUID             `json:"userId"`
				Scores []problemSetScoreCell `json:"scores"`
			} `json:"items"`
		} `json:"data"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Data.Items) != 2 {
		t.Fatalf("roster should include only active team owner and member: %+v", envelope.Data.Items)
	}
	var memberScores []problemSetScoreCell
	seen := map[uuid.UUID]bool{}
	for _, item := range envelope.Data.Items {
		seen[item.UserID] = true
		if item.UserID == member {
			memberScores = item.Scores
		}
	}
	if !seen[owner] || !seen[member] || seen[departed] {
		t.Fatalf("roster membership incorrect: %+v", envelope.Data.Items)
	}
	got := map[uuid.UUID]float64{}
	for _, cell := range memberScores {
		got[cell.ProblemID] = cell.Score
	}
	if got[p1.Problem.ID] != 80 || got[p2.Problem.ID] != 0 || len(got) != 2 {
		t.Fatalf("scores should retain historical max and real zero, excluding contest/temp: %#v", got)
	}
	for _, token := range []string{outsiderToken, adminToken} {
		denied := doJSON(t, s, "GET", fmt.Sprintf("/problem-sets/%s/scores", setID), token, "")
		if denied.Code != 403 && denied.Code != 404 {
			t.Fatalf("outsider/admin scores access: %d %s", denied.Code, denied.Body.String())
		}
	}
}
