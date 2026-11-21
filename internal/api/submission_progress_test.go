package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
)

func TestSubmissionEventStreamShowsLiveCasesAndRestoresSnapshot(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	owner, token, err := s.auth.Register("stream-owner@example.com", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	_, otherToken, err := s.auth.Register("stream-other@example.com", "password1234", "Other")
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.problemService.CreateProblem(owner.ID, problem.ProblemInput{Slug: "live-task", Branches: []problem.LocalizedContent{{Branch: "Default", Language: "en-US", Title: "Live fixture"}}, TypeCode: "traditional", Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, owner.ID, "live-task", created.CurrentRevision.ID, "publish live fixture"); err != nil {
		t.Fatal(err)
	}
	tests := publishTestdataFixture(t, s, owner.ID, "live-task", "traditional", []problem.DraftGroup{{Name: "sample", ScoringType: "sum", Score: 100, Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "private test input"}, ExpectedOutput: problem.Asset{Text: "private answer"}}}}})
	view, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{Actor: owner.ID, ProblemSlug: "live-task", Language: "cpp/17", SourceText: "int main(){}"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.Router())
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connect := func(access string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/submissions/"+view.ID.String()+"/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+access)
		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	forbidden := connect(otherToken)
	forbidden.Body.Close()
	if forbidden.StatusCode != http.StatusForbidden {
		t.Fatal("private submission progress visible to another user")
	}
	response := connect(token)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" || response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("stream is not immediately flushable")
	}
	readSnapshot := func(scanner *bufio.Scanner) judge.SubmissionView {
		t.Helper()
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			raw := strings.TrimPrefix(line, "data: ")
			if strings.Contains(raw, "private test input") || strings.Contains(raw, "private answer") {
				t.Fatal("test content leaked through progress")
			}
			var snapshot judge.SubmissionView
			if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
				t.Fatal(err)
			}
			if snapshot.CurrentRevision.JobID != view.CurrentRevision.JobID {
				continue
			}
			return snapshot
		}
		t.Fatalf("stream ended before its snapshot: %v", scanner.Err())
		return judge.SubmissionView{}
	}
	scanner := bufio.NewScanner(response.Body)
	if initial := readSnapshot(scanner); initial.CurrentRevision.Status != judge.SubmissionStatusQueued {
		t.Fatal("initial snapshot missing")
	}
	progress := judge.JobProgress{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: 1, Phase: judge.ProgressCaseStarted, Case: &judge.CaseProgress{CaseID: tests.Groups[0].Cases[0].ID.String(), CaseNo: 1}}
	if err := s.judgeService.ApplyProgress("1-1", progress); err != nil {
		t.Fatal(err)
	}
	if live := readSnapshot(scanner); live.CurrentRevision.CaseResults[0].Status != "running" {
		t.Fatal("case start was not streamed")
	}
	progress.Phase = judge.ProgressCaseFinished
	progress.Case.Verdict = "accepted"
	progress.Case.Score = 100
	if err := s.judgeService.ApplyProgress("1-2", progress); err != nil {
		t.Fatal(err)
	}
	if live := readSnapshot(scanner); live.CurrentRevision.Progress.Completed != 1 || live.CurrentRevision.CaseResults[0].VerdictCode != "accepted" {
		t.Fatal("AC was not streamed before terminal result")
	}
	response.Body.Close()
	reconnect := connect(token)
	defer reconnect.Body.Close()
	if latest := readSnapshot(bufio.NewScanner(reconnect.Body)); latest.CurrentRevision.Progress.Completed != 1 || latest.CurrentRevision.Progress.Version != "1-2" {
		t.Fatal("reconnect lost the latest progress")
	}
}
