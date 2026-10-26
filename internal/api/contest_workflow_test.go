package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hsoj/internal/domain"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
)

func TestContestDefaultsAndCSPHTTPProjection(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "contest-workflow-owner@example.com")
	reader, readerToken := fixUser(t, s, "contest-workflow-reader@example.com")
	tests := contestProblemFixture(t, s, owner.String(), "contest-workflow-private", problem.VisibilityPrivate)
	now := time.Now().UTC()
	var contest domain.Contest
	for _, format := range []string{"fully_open", "csp", "noi", "acm", "cf"} {
		payload := fmt.Sprintf(`{"name":"Workflow %s","startsAt":%q,"endsAt":%q,"format":%q,"participation":"open","maxSubmissionsPerProblem":3,"problems":[{"label":"A","problemSlug":"contest-workflow-private","points":100}]}`, format, now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339), format)
		r := doJSON(t, s, "POST", "/contests", ownerToken, payload)
		if r.Code != 201 {
			t.Fatalf("create %s: %d %s", format, r.Code, r.Body.String())
		}
		var result struct {
			Data domain.Contest `json:"data"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		penalty, freeze := 0, 0
		if format == "acm" || format == "cf" {
			penalty, freeze = 20, 60
		}
		if result.Data.PenaltyMinutes != penalty || result.Data.FreezeMinutes != freeze {
			t.Fatalf("wrong %s defaults: %+v", format, result.Data)
		}
		if format == "csp" {
			contest = result.Data
		}
	}
	base := "/contests/" + contest.ID.String()
	if r := doJSON(t, s, "GET", base+"/problems/A", readerToken, ""); r.Code != 200 || strings.Contains(r.Body.String(), `"stats"`) {
		t.Fatalf("scoped private statement: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(t, s, "GET", "/problems/contest-workflow-private", readerToken, ""); r.Code != 404 {
		t.Fatal("contest granted ordinary problem access", r.Code)
	}
	if r := doJSON(t, s, "GET", base, readerToken, ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"scoreboard":false`) {
		t.Fatal("CSP scoreboard tab was allowed", r.Code, r.Body.String())
	}
	r := doJSON(t, s, "POST", base+"/submit", readerToken, `{"problemLabel":"A","language":"python/3","source":"print(2)"}`)
	if r.Code != 202 {
		t.Fatalf("contest submission: %d %s", r.Code, r.Body.String())
	}
	var created struct {
		Data judge.SubmissionView `json:"data"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	v := created.Data
	if v.UserID != reader || v.ContestID != contest.ID {
		t.Fatal("contest linkage lost")
	}
	if err := s.judgeService.ApplyResult(judge.JobResult{JobID: v.CurrentRevision.JobID.String(), RunID: v.CurrentRevision.RunID, Attempt: 1, Verdict: "compile_error", CaseCount: 1, CompileError: "\x1b[31mcompiler information\x1b[0m", CaseResults: []judge.CaseResult{{JobID: v.CurrentRevision.JobID.String(), RunID: v.CurrentRevision.RunID, CaseID: tests.Groups[0].Cases[0].ID.String(), CaseNo: 1, Verdict: "compile_error", Message: "compiler information"}}}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/submissions/" + v.ID.String(), "/submissions/" + v.ID.String() + "/result", "/submissions/" + v.ID.String() + "/revisions"} {
		r := doJSON(t, s, "GET", path, readerToken, "")
		if r.Code != 200 {
			t.Fatal(path, r.Code, r.Body.String())
		}
		for _, field := range []string{`"verdict":`, `"verdictCode":`, `"score":`, `"cases":`, `"progress":`, `"totalTimeMs":`} {
			if strings.Contains(r.Body.String(), field) {
				t.Fatalf("%s disclosed %s", path, field)
			}
		}
		if !strings.Contains(r.Body.String(), "compiler information") {
			t.Fatal("compilation information unavailable")
		}
	}
	preview := fmt.Sprintf("/submissions/%s/revisions/%s/cases/%s/previews", v.ID, v.CurrentRevision.ID, tests.Groups[0].Cases[0].ID)
	if r := doJSON(t, s, "GET", preview, readerToken, ""); r.Code != 403 {
		t.Fatal("contest preview was allowed", r.Code)
	}
	if r := doJSON(t, s, "POST", "/submissions", readerToken, `{"problemSlug":"contest-workflow-private","language":"python/3","source":"print(2)"}`); r.Code != 403 || !strings.Contains(r.Body.String(), "contest_submission_required") {
		t.Fatal("ordinary submission escaped contest rules", r.Code, r.Body.String())
	}
	if r := doJSON(t, s, "POST", "/problems/contest-workflow-private/ide/run", readerToken, `{"language":"python/3","source":"print(2)","input":""}`); r.Code != 403 {
		t.Fatal("ordinary IDE escaped contest rules", r.Code)
	}
	// Verify the actual SSE boundary rather than only an internal view.
	stream := httptest.NewServer(s.Router())
	defer stream.Close()
	req, _ := http.NewRequest("GET", stream.URL+"/submissions/"+v.ID.String()+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+readerToken)
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(response.Body)
	found := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"currentRevision"`) {
			found = true
			if strings.Contains(line, `"score":`) {
				t.Fatal("SSE disclosed score")
			}
			break
		}
	}
	response.Body.Close()
	if !found {
		t.Fatal("no projected SSE snapshot", scanner.Err())
	}
	end := now.Add(-time.Second)
	if _, err := s.domainService.UpdateContest(owner, contest.ID, domain.ContestUpdate{EndsAt: &end, Reason: "finish contest fixture"}); err != nil {
		t.Fatal(err)
	}
	if r := doJSON(t, s, "GET", "/submissions/"+v.ID.String(), readerToken, ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"verdictCode":"compile_error"`) {
		t.Fatal("results did not become visible after the end", r.Code, r.Body.String())
	}
}
