package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/storage"
)

func TestJudgeArtifactRawSupportsSingleByteRanges(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "artifact-range@example.test")
	content := []byte("0123456789")
	digest := sha256.Sum256(content)
	scope := storage.JudgeArtifactScope{
		JobID: uuid.NewString(), RunID: uuid.NewString(), Attempt: 1,
		CaseID: "case-1", Kind: "output", SHA256: hex.EncodeToString(digest[:]),
	}
	id := uuid.New()
	slug := "artifact-range"
	if err := s.storageService.SeedJudgeArtifactFixture(id, owner, slug, scope, content); err != nil {
		t.Fatal(err)
	}
	if response := doJSON(t, s, http.MethodGet, "/personal/files/"+id.String()+"/raw", ownerToken, ""); response.Code != http.StatusForbidden {
		t.Fatalf("unrecognized judge category fell through generic download: %d", response.Code)
	}
	record, err := s.storageService.Record(id.String())
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Range", "bytes=2-5")
	response := httptest.NewRecorder()
	s.streamRawRecord(response, req, record)
	if response.Code != http.StatusPartialContent || response.Body.String() != "2345" || response.Header().Get("Content-Range") != "bytes 2-5/10" {
		t.Fatalf("range response: status=%d headers=%v body=%q", response.Code, response.Header(), response.Body.String())
	}
	if response.Header().Get("Accept-Ranges") != "bytes" || response.Header().Get("Content-Length") != "4" {
		t.Fatalf("range headers: %v", response.Header())
	}

	suffix := httptest.NewRequest(http.MethodGet, "/", nil)
	suffix.Header.Set("Range", "bytes=-4")
	suffixResponse := httptest.NewRecorder()
	s.streamRawRecord(suffixResponse, suffix, record)
	if suffixResponse.Code != http.StatusPartialContent || suffixResponse.Body.String() != "6789" {
		t.Fatalf("suffix range response: status=%d body=%q", suffixResponse.Code, suffixResponse.Body.String())
	}

	stale := httptest.NewRequest(http.MethodGet, "/", nil)
	stale.Header.Set("Range", "bytes=2-5")
	stale.Header.Set("If-Range", `"stale"`)
	staleResponse := httptest.NewRecorder()
	s.streamRawRecord(staleResponse, stale, record)
	if staleResponse.Code != http.StatusOK || staleResponse.Body.String() != string(content) {
		t.Fatalf("stale If-Range response: status=%d body=%q", staleResponse.Code, staleResponse.Body.String())
	}

	bad := httptest.NewRequest(http.MethodGet, "/", nil)
	bad.Header.Set("Range", "bytes=10-")
	badResponse := httptest.NewRecorder()
	s.streamRawRecord(badResponse, bad, record)
	if badResponse.Code != http.StatusRequestedRangeNotSatisfiable || badResponse.Header().Get("Content-Range") != "bytes */10" {
		t.Fatalf("unsatisfiable range response: status=%d headers=%v", badResponse.Code, badResponse.Header())
	}
}

func TestTemporaryResultArtifactRawUsesJudgeAuthorization(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "temporary-artifact-owner@example.test")
	admin, adminToken := fixUser(t, s, "temporary-artifact-admin@example.test")
	if err := s.auth.SetRole(admin, "admin"); err != nil {
		t.Fatal(err)
	}
	_, outsiderToken := fixUser(t, s, "temporary-artifact-outsider@example.test")
	input, err := s.storageService.PutNamed(context.Background(), storage.UserData, owner, "", "one.in", "1", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	answer, err := s.storageService.PutNamed(context.Background(), storage.UserData, owner, "", "one.out", "2", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	var jobID, runID string
	view, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{
		Actor: owner, Language: "python/3", Temporary: &judge.TemporaryInput{TypeCode: "traditional", Source: "print(2)", Files: []judge.TemporaryFile{{Name: "one.in", FileID: uuid.MustParse(input.ID)}, {Name: "one.out", FileID: uuid.MustParse(answer.ID)}}},
	}, func(_ context.Context, job judge.Job) error { jobID, runID = job.JobID, job.RunID; return nil })
	if err != nil {
		t.Fatal(err)
	}
	caseID := view.CurrentRevision.ExpectedCaseIDs[0]
	ref := seedJudgeResultArtifact(t, s, owner, "", jobID, runID, 1, caseID, "output", "temporary result")
	if err := s.judgeService.ApplyResult(judge.JobResult{
		JobID: jobID, RunID: runID, Attempt: 1, Verdict: "accepted", CaseCount: 1,
		CaseResults: []judge.CaseResult{{JobID: jobID, RunID: runID, CaseID: caseID, CaseNo: 1, Verdict: "accepted", OutputFile: ref}},
	}); err != nil {
		t.Fatal(err)
	}
	result, err := s.judgeService.View(owner, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	fileID := result.CurrentRevision.CaseResults[0].Artifacts.Output.FileID.String()
	for _, tc := range []struct {
		token string
		want  int
	}{{ownerToken, http.StatusOK}, {adminToken, http.StatusOK}, {outsiderToken, http.StatusForbidden}} {
		response := doJSON(t, s, http.MethodGet, "/personal/files/"+fileID+"/raw", tc.token, "")
		if response.Code != tc.want || tc.want == http.StatusOK && response.Body.String() != "temporary result" {
			t.Fatalf("temporary raw artifact: status=%d body=%q want=%d", response.Code, response.Body.String(), tc.want)
		}
	}
}
