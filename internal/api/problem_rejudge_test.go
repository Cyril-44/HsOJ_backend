package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hsoj/internal/judge"
	"hsoj/internal/problem"
)

func TestProblemRejudgeRouteAndScoringHistory(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "rejudge-owner@example.com")
	admin, adminToken := fixUser(t, s, "rejudge-admin@example.com")
	if err := s.auth.SetRole(admin, "admin"); err != nil {
		t.Fatal(err)
	}
	detail, err := s.problemService.CreateProblem(owner, problem.ProblemInput{Slug: "rejudge-task", TypeCode: "traditional", Visibility: problem.VisibilityPublic, Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Scores"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(owner, detail.Slug, detail.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	groups := []problem.DraftGroup{{Name: "Sub3", Score: 100, ScoringType: "sum", Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "PRIVATE_INPUT"}, ExpectedOutput: problem.Asset{Text: "PRIVATE_ANSWER"}}}}}
	publishTestdataFixture(t, s, owner, detail.Slug, "traditional", groups)
	view, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{Actor: owner, ProblemSlug: detail.Slug, Language: "cpp/17", SourceText: "int main(){}"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	groups[0].Score = 10
	if _, err := s.problemService.PublishTestdataDraft(owner, detail.Slug, problem.DraftInput{ExpectedVersion: 1, TypeCode: "traditional", Groups: groups, Reason: "correct Sub3"}); err != nil {
		t.Fatal(err)
	}
	path := "/problems/" + detail.Slug + "/rejudge"
	for _, token := range []string{ownerToken, ""} {
		response := doJSON(t, s, http.MethodPost, path, token, `{"reason":"rejudge all"}`)
		if response.Code != http.StatusForbidden && response.Code != http.StatusUnauthorized {
			t.Fatalf("non-admin accepted: %d %s", response.Code, response.Body.String())
		}
	}
	response := doKey(t, s, http.MethodPost, path, adminToken, "batch-rejudge-1", `{"reason":"rejudge all"}`)
	if response.Code != http.StatusAccepted || !strings.Contains(response.Body.String(), `"queued":1`) {
		t.Fatalf("admin batch: %d %s", response.Code, response.Body.String())
	}
	// Retrying the same operation must not create another evaluation run.
	response = doKey(t, s, http.MethodPost, path, adminToken, "batch-rejudge-1", `{"reason":"rejudge all"}`)
	current, err := s.judgeService.View(owner, view.ID)
	if response.Code != http.StatusAccepted || err != nil || len(current.Revisions) != 2 {
		t.Fatal("batch retry created duplicate revisions")
	}
	history := doJSON(t, s, http.MethodGet, "/problems/"+detail.Slug+"/testdata/draft/history", ownerToken, "")
	var parsed struct {
		Data struct {
			Items []problem.DraftHistoryEntry `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(history.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Data.Items) != 2 || parsed.Data.Items[0].Groups[0].Score != 10 || parsed.Data.Items[1].Groups[0].Score != 100 || parsed.Data.Items[0].Groups[0].CaseCount != 1 {
		t.Fatalf("history lost per-version scores: %s", history.Body.String())
	}
	if strings.Contains(history.Body.String(), "PRIVATE_") {
		t.Fatal("score preview leaked test contents")
	}
}
