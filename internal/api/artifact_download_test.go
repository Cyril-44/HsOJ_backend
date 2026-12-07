package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/storage"
	teamModel "hsoj/internal/team"
)

type artifactReferenceFixture struct{}

func (artifactReferenceFixture) PrepareJudgeArtifact(_ context.Context, id string, owner uuid.UUID, slug string, size int64, scope judge.JudgeArtifactScope) (judge.StoredObject, error) {
	return judge.StoredObject{ID: id, ObjectKey: id, OwnerID: owner, ProblemSlug: slug, Bytes: size, SHA256: scope.SHA256, Category: string(storage.JudgeArtifact)}, nil
}

func (artifactReferenceFixture) RegisterJudgeArtifacts(context.Context, *sql.Tx, []judge.StoredObject) error {
	return nil
}

func TestContestJudgeArtifactRawAndBatchDownloadsRequireManager(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "artifact-manager@example.test")
	entrant, entrantToken := fixUser(t, s, "artifact-entrant@example.test")
	slug := "artifact-" + uuid.NewString()[:8]
	testdata := contestProblemFixture(t, s, owner.String(), slug, false)
	now := time.Now().UTC()
	contest, err := s.teamService.CreateContest(owner, teamModel.ContestInput{
		Name: "Artifact access", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: teamModel.FormatFullyOpen,
		Grants:   []teamModel.ContestGrant{{SubjectKind: "user", SubjectID: entrant, Permission: "view", Effect: "allow"}},
		Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}},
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
	outputRef := seedJudgeResultArtifact(t, s, entrant, slug, job.JobID, job.RunID, job.Attempt, job.Tests[0].CaseID, "output", "private output")
	if err := s.judgeService.ApplyResult(judge.JobResult{
		JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, Verdict: "wrong_answer", CaseCount: 1,
		CaseResults: []judge.CaseResult{{JobID: job.JobID, RunID: job.RunID, CaseID: job.Tests[0].CaseID, CaseNo: 1, Verdict: "wrong_answer", OutputFile: outputRef}},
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
	if response := get(ownerToken, "/personal/files/"+outputID+"/raw"); response.Code != http.StatusOK || response.Body.String() != "private output" {
		t.Fatalf("manager raw artifact download: %d %s", response.Code, response.Body.String())
	}
	if response := get(ownerToken, "/personal/files/"+outputID+"/download-url"); response.Code != http.StatusOK {
		t.Fatalf("manager signed/raw metadata: %d %s", response.Code, response.Body.String())
	}
	if response := get(entrantToken, "/personal/files/"+outputID+"/raw"); response.Code != http.StatusForbidden {
		t.Fatalf("entrant raw artifact download: %d %s", response.Code, response.Body.String())
	}
	if response := get(entrantToken, "/personal/files/"+testID+"/raw"); response.Code != http.StatusForbidden {
		t.Fatalf("entrant downloaded generic testdata: %d %s", response.Code, response.Body.String())
	}

	batch := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"entries": []map[string]string{{"name": "output.txt", "fileId": outputID}}})
		req := httptest.NewRequest(http.MethodPost, "/personal/files/download-batch", strings.NewReader(string(body)))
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
		req := httptest.NewRequest(http.MethodPost, "/personal/files/download-batch", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+entrantToken)
		recorder := httptest.NewRecorder()
		s.Router().ServeHTTP(recorder, req)
		return recorder
	}(); response.Code != http.StatusForbidden {
		t.Fatalf("entrant batch generic testdata download: %d %s", response.Code, response.Body.String())
	}
}

func TestSQLTemporarySubmissionRejectsRememberedJudgeArtifacts(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("LIVE_DATABASE_URL not set")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "artifact-sql-a", JWTRefreshSecret: "artifact-sql-r"})
	closeFixture(t, s)
	sinkBootstrapAdmin(t, s)
	owner, _ := fixUser(t, s, "artifact-sql-"+uuid.NewString()+"@example.test")
	slug := "artifact-sql-" + uuid.NewString()[:8]
	contestProblemFixture(t, s, owner.String(), slug, true)
	view, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{Actor: owner, ProblemSlug: slug, Language: "python/3", SourceText: "print(2)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.CurrentRevision.ExpectedCaseIDs) != 1 {
		t.Fatalf("SQL submission case IDs: %+v", view.CurrentRevision.ExpectedCaseIDs)
	}
	// A result reference enters the canonical judge-artifact relation without
	// requiring an external object server in this SQL authorization test.
	s.judgeService.SetArtifactStore(artifactReferenceFixture{})
	artifactID := uuid.New()
	artifactContent := []byte("remembered protected output")
	digest := sha256.Sum256(artifactContent)
	if err := s.judgeService.ApplyResult(judge.JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: view.CurrentRevision.RevisionNo, Verdict: "wrong_answer", CaseCount: 1,
		CaseResults: []judge.CaseResult{{JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, CaseID: view.CurrentRevision.ExpectedCaseIDs[0], CaseNo: 1, Verdict: "wrong_answer", OutputFile: &judge.ArtifactRef{ID: artifactID.String(), Bytes: int64(len(artifactContent)), SHA256: hex.EncodeToString(digest[:])}}},
	}); err != nil {
		t.Fatal(err)
	}
	put := func(content string) uuid.UUID {
		t.Helper()
		file, err := s.storageService.Put(context.Background(), storage.UserData, owner, "", content, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		return uuid.MustParse(file.ID)
	}
	inputID, answerID := put("1"), put("2")
	createTemporary := func(source uuid.UUID, in uuid.UUID, reason string) error {
		t.Helper()
		metadata := &judge.TemporaryInput{
			TypeCode: "traditional", SourceFileID: source, Files: []judge.TemporaryFile{{Name: "one.in", FileID: in}, {Name: "one.out", FileID: answerID}},
		}
		if source == uuid.Nil {
			metadata.Source = "print(2)"
		} else {
			metadata.Files = append(metadata.Files, judge.TemporaryFile{Name: "main.py", FileID: source})
		}
		_, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{Actor: owner, Language: "python/3", Reason: reason, Temporary: metadata}, nil)
		return err
	}
	if err := createTemporary(artifactID, inputID, "artifact source ingress"); err != judge.ErrInvalidSubmission {
		t.Fatalf("remembered judge output accepted as temporary source: %v", err)
	}
	if err := createTemporary(uuid.Nil, artifactID, "artifact input ingress"); err != judge.ErrInvalidSubmission {
		t.Fatalf("remembered judge output accepted as temporary input: %v", err)
	}
	if err := createTemporary(uuid.Nil, inputID, "ordinary temporary fixture"); err != nil {
		t.Fatalf("ordinary owned temporary inputs rejected: %v", err)
	}
}
