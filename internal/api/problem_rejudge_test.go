package api

import (
	"context"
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
	moderator, moderatorToken := fixUser(t, s, "rejudge-moderator@example.com")
	if err := s.auth.SetRole(admin, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.auth.SetRole(moderator, "moderator"); err != nil {
		t.Fatal(err)
	}
	detail, err := s.problemService.CreateProblem(owner, problem.ProblemInput{Slug: "rejudge-task", TypeCode: "traditional", Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Scores"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, owner, detail.Slug, detail.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	groups := []problem.DraftGroup{{Name: "Sub3", Score: 100, ScoringType: "sum", Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "PRIVATE_INPUT"}, ExpectedOutput: problem.Asset{Text: "PRIVATE_ANSWER"}}}}}
	publishTestdataFixture(t, s, owner, detail.Slug, "traditional", groups)
	view, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{Actor: owner, ProblemSlug: detail.Slug, Language: "cpp/17", SourceText: "int main(){}"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	groups[0].Score = 10
	if _, err := publishDataset(s.problemService, owner, detail.Slug, datasetInput{ExpectedVersion: 1, TypeCode: "traditional", Groups: groups, Reason: "correct Sub3"}); err != nil {
		t.Fatal(err)
	}
	path := "/admin/problems/" + detail.Slug + "/rejudge"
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
	response = doJSON(t, s, http.MethodPost, "/admin/users/permissions", adminToken, `{"reason":"grant problem management","updates":[{"userId":"`+moderator.String()+`","allow":["problem.manage_all"]}]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("grant problem manager: %d %s", response.Code, response.Body.String())
	}
	response = doJSON(t, s, http.MethodGet, "/admin/logs", moderatorToken, "")
	if response.Code != http.StatusForbidden {
		t.Fatalf("problem manager gained platform admin access: %d %s", response.Code, response.Body.String())
	}
	response = doKey(t, s, http.MethodPost, path, moderatorToken, "batch-rejudge-moderator", `{"reason":"rejudge all"}`)
	if response.Code != http.StatusAccepted {
		t.Fatalf("problem manager batch rejudge: %d %s", response.Code, response.Body.String())
	}
	history, err := s.problemService.History(owner, detail.Slug, "", 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := map[float64]bool{}
	for _, entry := range history.Items {
		snapshot, err := s.problemService.HistoryDetail(owner, detail.Slug, entry.ID)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Testdata != nil && len(snapshot.Testdata.Groups) > 0 {
			found[snapshot.Testdata.Groups[0].Score] = true
		}
	}
	if !found[10] || !found[100] {
		t.Fatal("whole-problem history lost old scores")
	}
}
