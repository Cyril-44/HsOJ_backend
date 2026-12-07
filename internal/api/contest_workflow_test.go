package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hsoj/internal/judge"
	teamModel "hsoj/internal/team"
)

func TestContestDefaultsAndCSPHTTPProjection(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "contest-workflow-owner@example.com")
	reader, readerToken := fixUser(t, s, "contest-workflow-reader@example.com")
	tests := contestProblemFixture(t, s, owner.String(), "contest-workflow-private", false)
	now := time.Now().UTC()
	var contest teamModel.Contest
	for _, format := range []string{"fully_open", "csp", "noi", "acm", "cf"} {
		payload := fmt.Sprintf(`{"name":"Workflow %s","startsAt":%q,"endsAt":%q,"grants":[{"subjectKind":"sitewide","permission":"view","effect":"allow"}],"format":%q,"maxSubmissionsPerProblem":3,"problems":[{"label":"A","problemSlug":"contest-workflow-private","points":100}]}`, format, now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339), format)
		r := doJSON(t, s, "POST", "/contests", ownerToken, payload)
		if r.Code != 201 {
			t.Fatalf("create %s: %d %s", format, r.Code, r.Body.String())
		}
		var result struct {
			Data teamModel.Contest `json:"data"`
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
		base := "/contests/" + result.Data.ID.String()
		if detail := doJSON(t, s, "GET", base, ownerToken, ""); detail.Code != 200 || !strings.Contains(detail.Body.String(), `"scoreboard":true`) {
			t.Fatalf("%s manager has no scoreboard tab: %d %s", format, detail.Code, detail.Body.String())
		}
		if board := doJSON(t, s, "GET", base+"/scoreboard", ownerToken, ""); board.Code != 200 {
			t.Fatalf("%s manager cannot load scoreboard: %d %s", format, board.Code, board.Body.String())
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
	if v.CurrentRevision.IsOpenSource || v.TeamID != uuid.Nil {
		t.Fatal("contest submission was not private/personal")
	}
	for _, extra := range []string{`"openSource":true`, `"teamId":"` + uuid.NewString() + `"`} {
		r := doJSON(t, s, "POST", base+"/submit", readerToken, `{"problemLabel":"A","language":"python/3","source":"print(2)",`+extra+`}`)
		if r.Code != 400 {
			t.Fatal("contest subject/sharing override accepted", r.Code, r.Body.String())
		}
	}
	list := doJSON(t, s, "GET", base+"/submissions?page=1&pageSize=1", readerToken, "")
	if list.Code != 200 || !strings.Contains(list.Body.String(), v.ID.String()) || !strings.Contains(list.Body.String(), `"total":1`) {
		t.Fatal("contest records missing", list.Code, list.Body.String())
	}
	_, otherToken := fixUser(t, s, "contest-workflow-other@example.com")
	other := doJSON(t, s, "GET", base+"/submissions?page=1", otherToken, "")
	if other.Code != 200 || strings.Contains(other.Body.String(), v.ID.String()) {
		t.Fatal("private contest submission listed for another contestant", other.Code, other.Body.String())
	}
	if v.UserID != reader || v.ContestID != contest.ID {
		t.Fatal("contest linkage lost")
	}
	compileRef := seedJudgeResultArtifact(t, s, reader, "contest-workflow-private", v.CurrentRevision.JobID.String(), v.CurrentRevision.RunID, 1, "", "compileOutput", "compiler information")
	if err := s.judgeService.ApplyResult(judge.JobResult{JobID: v.CurrentRevision.JobID.String(), RunID: v.CurrentRevision.RunID, Attempt: 1, Verdict: "compile_error", CaseCount: 1, CompileFile: compileRef, CaseResults: []judge.CaseResult{{JobID: v.CurrentRevision.JobID.String(), RunID: v.CurrentRevision.RunID, CaseID: tests.Groups[0].Cases[0].ID.String(), CaseNo: 1, Verdict: "compile_error", Message: "compiler information"}}}); err != nil {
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
	if _, err := s.teamService.UpdateContest(owner, contest.ID, teamModel.ContestUpdate{EndsAt: &end, Reason: "finish contest fixture"}); err != nil {
		t.Fatal(err)
	}
	if r := doJSON(t, s, "GET", "/submissions/"+v.ID.String(), readerToken, ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"verdictCode":"compile_error"`) {
		t.Fatal("results did not become visible after the end", r.Code, r.Body.String())
	}
}

func TestCSPStreamStopsChangingAtCompilation(t *testing.T) {
	s := fixServer(t)
	owner, _ := fixUser(t, s, "sealed-stream@example.com")
	_, token := fixUser(t, s, "sealed-stream-contestant@example.com")
	tests := contestProblemFixture(t, s, owner.String(), "sealed-stream", false)
	now := time.Now().UTC()
	c, err := s.teamService.CreateContest(owner, teamModel.ContestInput{Name: "Sealed stream", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: teamModel.FormatCSP, Grants: []teamModel.ContestGrant{{SubjectKind: "sitewide", SubjectID: uuid.Nil, Permission: "view", Effect: "allow"}}, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: "sealed-stream", Points: 100}}})
	if err != nil {
		t.Fatal(err)
	}
	r := doJSON(t, s, "POST", "/contests/"+c.ID.String()+"/submit", token, `{"problemLabel":"A","language":"python/3","source":"print(2)"}`)
	var created struct {
		Data judge.SubmissionView `json:"data"`
	}
	if r.Code != 202 || json.Unmarshal(r.Body.Bytes(), &created) != nil {
		t.Fatal(r.Code, r.Body.String())
	}
	v := created.Data
	server := httptest.NewServer(s.Router())
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/submissions/"+v.ID.String()+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	snapshots := make(chan judge.SubmissionView, 16)
	go func() {
		defer close(snapshots)
		scan := bufio.NewScanner(response.Body)
		for scan.Scan() {
			line := scan.Text()
			if strings.HasPrefix(line, "data: ") {
				var next judge.SubmissionView
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &next) == nil && next.ID == v.ID {
					snapshots <- next
				}
			}
		}
	}()
	read := func() judge.SubmissionView {
		t.Helper()
		select {
		case next := <-snapshots:
			return next
		case <-ctx.Done():
			t.Fatal("missing compilation event")
			return judge.SubmissionView{}
		}
	}
	read()
	event := judge.JobProgress{JobID: v.CurrentRevision.JobID.String(), RunID: v.CurrentRevision.RunID, Attempt: 1, Phase: judge.ProgressCompiling}
	if err := s.judgeService.ApplyProgress("500-1", event); err != nil {
		t.Fatal(err)
	}
	read()
	event.Phase = judge.ProgressCompiled
	if err := s.judgeService.ApplyProgress("500-2", event); err != nil {
		t.Fatal(err)
	}
	compiled := read()
	if compiled.ResultVisibility != "compile_only" || compiled.CurrentRevision.CompilationStatus != "succeeded" {
		t.Fatal("participant's submission was not sealed immediately")
	}
	end := time.Now().UTC().Add(-time.Second)
	if _, err := s.teamService.UpdateContest(owner, c.ID, teamModel.ContestUpdate{EndsAt: &end, Reason: "exercise aggregate stream"}); err != nil {
		t.Fatal(err)
	}
	event.Phase = judge.ProgressCaseStarted
	event.Case = &judge.CaseProgress{CaseID: tests.Groups[0].Cases[0].ID.String(), CaseNo: 1}
	if err := s.judgeService.ApplyProgress("500-3", event); err != nil {
		t.Fatal(err)
	}
	aggregateRunning := read()
	if aggregateRunning.ResultVisibility != "aggregate" || aggregateRunning.CurrentRevision.Status != judge.SubmissionStatusRunning || len(aggregateRunning.CurrentRevision.CaseResults) != 0 {
		t.Fatalf("aggregate stream projection: %+v", aggregateRunning)
	}
	event.Phase = judge.ProgressCaseFinished
	event.Case.Verdict, event.Case.Score, event.Case.TimeMS = "accepted", 100, 987
	if err := s.judgeService.ApplyProgress("500-4", event); err != nil {
		t.Fatal(err)
	}
	select {
	case extra := <-snapshots:
		t.Fatalf("partial testcase event changed aggregate view: %+v", extra)
	case <-time.After(200 * time.Millisecond):
	}
	result := judge.JobResult{JobID: event.JobID, RunID: event.RunID, Attempt: 1, Verdict: "accepted", CaseCount: 1, Score: 100, TotalTimeMS: 987, CaseResults: []judge.CaseResult{{JobID: event.JobID, RunID: event.RunID, CaseID: event.Case.CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: 987}}}
	if err := s.judgeService.ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	select {
	case final := <-snapshots:
		if final.ResultVisibility != "aggregate" || final.CurrentRevision.Score != 100 || final.CurrentRevision.TotalTimeMS != 987 {
			t.Fatalf("aggregate terminal result was not revealed: %+v", final)
		}
	case <-ctx.Done():
		t.Fatal("aggregate terminal event was not emitted")
	}
	response.Body.Close()
}
