package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/judge"
)

func TestContestJudgeArtifactRawAndBatchDownloadsRequireManager(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "artifact-manager@example.test")
	entrant, entrantToken := fixUser(t, s, "artifact-entrant@example.test")
	slug := "artifact-" + uuid.NewString()[:8]
	testdata := contestProblemFixture(t, s, owner.String(), slug, false)
	now := time.Now().UTC()
	contest, err := s.domainService.CreateContest(owner, domain.ContestInput{
		Name: "Artifact access", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: domain.FormatFullyOpen,
		Grants:   []domain.ContestGrant{{SubjectKind: "user", SubjectID: entrant, Permission: "view", Effect: "allow"}},
		Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var job judge.Job
	view, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{
		Actor: entrant, ContestID: contest.ID, ProblemSlug: slug, Language: "python/3", SourceText: "print(2)",
	}, func(_ context.Context, queued judge.Job) error { job = queued; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.judgeService.ApplyResult(judge.JobResult{
		JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, Verdict: "wrong_answer", CaseCount: 1,
		CaseResults: []judge.CaseResult{{JobID: job.JobID, RunID: job.RunID, CaseID: job.Tests[0].CaseID, CaseNo: 1, Verdict: "wrong_answer", Output: "private output"}},
	}); err != nil {
		t.Fatal(err)
	}
	stored, err := s.judgeService.View(owner, view.ID)
	if err != nil || stored.CurrentRevision.CaseResults[0].Artifacts.Output == nil {
		t.Fatalf("fixture output artifact unavailable: %v", err)
	}
	outputID := stored.CurrentRevision.CaseResults[0].Artifacts.Output.FileID.String()
	testID := testdata.Groups[0].Cases[0].Input.FileID.String()

	get := func(token, path string) *httptest.ResponseRecorder {
		t.Helper()
		return doJSON(t, s, http.MethodGet, path, token, "")
	}
	if response := get(ownerToken, "/files/"+outputID+"/raw"); response.Code != http.StatusOK || response.Body.String() != "private output" {
		t.Fatalf("manager raw artifact download: %d %s", response.Code, response.Body.String())
	}
	if response := get(ownerToken, "/files/"+outputID+"/download-url"); response.Code != http.StatusOK {
		t.Fatalf("manager signed/raw metadata: %d %s", response.Code, response.Body.String())
	}
	if response := get(entrantToken, "/files/"+outputID+"/raw"); response.Code != http.StatusForbidden {
		t.Fatalf("entrant raw artifact download: %d %s", response.Code, response.Body.String())
	}
	if response := get(entrantToken, "/files/"+testID+"/raw"); response.Code != http.StatusForbidden {
		t.Fatalf("entrant downloaded generic testdata: %d %s", response.Code, response.Body.String())
	}

	batch := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"entries": []map[string]string{{"name": "output.txt", "fileId": outputID}}})
		req := httptest.NewRequest(http.MethodPost, "/files/download-batch", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		s.Router().ServeHTTP(recorder, req)
		return recorder
	}
	if response := batch(ownerToken); response.Code != http.StatusOK {
		t.Fatalf("manager batch artifact download: %d %s", response.Code, response.Body.String())
	}
	if response := batch(entrantToken); response.Code != http.StatusForbidden {
		t.Fatalf("entrant batch artifact download: %d %s", response.Code, response.Body.String())
	}
	if response := func() *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"entries": []map[string]string{{"name": "input.txt", "fileId": testID}}})
		req := httptest.NewRequest(http.MethodPost, "/files/download-batch", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+entrantToken)
		recorder := httptest.NewRecorder()
		s.Router().ServeHTTP(recorder, req)
		return recorder
	}(); response.Code != http.StatusForbidden {
		t.Fatalf("entrant batch generic testdata download: %d %s", response.Code, response.Body.String())
	}
}
