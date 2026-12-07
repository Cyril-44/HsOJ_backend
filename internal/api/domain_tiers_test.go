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
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func TestSubmissionDomainGateHTTP(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	ownerID, _ := registerContentUser(t, s, "gate-owner@example.com")
	userID, userToken := registerContentUser(t, s, "gate-user@example.com")
	adminID, adminToken := registerContentUser(t, s, "gate-admin@example.com")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	testdata := contestProblemFixture(t, s, ownerID.String(), "gate-task", true)

	submit := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/submissions",
			strings.NewReader(`{"problemSlug":"gate-task","language":"python/3","source":"print(2)"}`))
		request.Header.Set("Authorization", "Bearer "+userToken)
		record := httptest.NewRecorder()

		s.Router().ServeHTTP(record, request)
		return record
	}

	// Control: the personal tier default-allows submissions in the root
	// domain.
	record := submit()
	if record.Code != http.StatusAccepted {
		t.Fatalf("baseline submission: %d %s", record.Code, record.Body.String())
	}
	var submission struct {
		Data struct {
			CurrentRevision struct {
				JobID string `json:"jobId"`
				RunID string `json:"runId"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &submission); err != nil {
		t.Fatal(err)
	}
	if err := s.judgeService.ApplyResult(judge.JobResult{
		JobID: submission.Data.CurrentRevision.JobID, RunID: submission.Data.CurrentRevision.RunID, Attempt: 1,
		Verdict: "Accepted", Score: 100, CaseCount: 1,
		CaseResults: []judge.CaseResult{{
			JobID: submission.Data.CurrentRevision.JobID, RunID: submission.Data.CurrentRevision.RunID,
			CaseID: testdata.Groups[0].Cases[0].ID.String(), CaseNo: 1, Verdict: "Accepted", Score: 100,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// A site-wide deny override (submission.create) blocks the personal
	// tier — the exact bitmask the batch-permission API writes.
	request := httptest.NewRequest(http.MethodPost, "/admin/users/permissions",
		strings.NewReader(`{"reason":"cheating wave","updates":[{"userId":"`+
			userID.String()+`","deny":["submission.create"]}]}`))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("apply global deny: %d %s", record.Code, record.Body.String())
	}
	record = submit()
	if record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "submission permission denied") {
		t.Fatalf("gated submission: %d %s", record.Code, record.Body.String())
	}

	// Domain-denied members cannot submit into team problems either.
	teamOwner, _ := registerContentUser(t, s, "gate-team-owner@example.com")
	team, err := s.teamService.CreateTeam(teamOwner, teamModel.TeamInput{Name: "GateTeam", JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	teamProblemFixture(t, s, teamOwner, "team-gate-task", true, team.ID)
	request = httptest.NewRequest(http.MethodPost, "/submissions",
		strings.NewReader(`{"problemSlug":"team-gate-task","language":"python/3","source":"print(2)"}`))
	request.Header.Set("Authorization", "Bearer "+userToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("non-member submitting team problem: %d %s", record.Code, record.Body.String())
	}
}

// teamProblemFixture creates a published team-domain problem (no testdata;
// used for read/permission checks only).
func teamProblemFixture(t *testing.T, s *Server, ownerID uuid.UUID, slug string, visibility bool, teamID uuid.UUID) {
	t.Helper()
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Team task"}},
		TypeCode: "traditional", Grants: testProblemGrants(visibility, teamID), TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, ownerID, slug, created.CurrentRevision.ID, "publish team fixture"); err != nil {
		t.Fatal(err)
	}
}

// TestHandleJudgeResultSkipsInvalidResults guards the "judge result consumer
// stopped: invalid submission" incident: semantically invalid results must be
// logged and skipped, never stop the consumer.
func TestHandleJudgeResultSkipsInvalidResults(t *testing.T) {
	s := contentTestServer(t)
	ownerID, _ := registerContentUser(t, s, "bad-result-owner@hsoj.local")
	testdata := contestProblemFixture(t, s, ownerID.String(), "bad-result-task", true)
	view, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{
		Actor: ownerID, ProblemSlug: "bad-result-task", Language: "python/3",
		SourceText: "print(2)",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	caseResults := []judge.CaseResult{{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID,
		CaseID: testdata.Groups[0].Cases[0].ID.String(), CaseNo: 1,
		Verdict: "Accepted", Score: 100, Sandbox: "isolate",
	}}
	valid := judge.JobResult{
		JobID: view.CurrentRevision.JobID.String(), SubmissionID: view.ID.String(), RevisionNo: 1,
		RunID: view.CurrentRevision.RunID, Attempt: 1, Verdict: "accepted", Score: 100,
		CaseCount: 1, CaseResults: caseResults,
	}
	if err := s.handleJudgeResult(context.Background(), valid); err != nil {
		t.Fatalf("valid result must apply: %v", err)
	}
	// The incident shape: a PascalCase verdict fails result validation; the
	// handler must swallow it (ACK + continue), not stop the consumer.
	invalid := valid
	invalid.Verdict = "SystemError"
	if err := s.handleJudgeResult(context.Background(), invalid); err != nil {
		t.Fatalf("invalid result must be skipped, not stop the consumer: %v", err)
	}
	unknown := valid
	unknown.JobID = uuid.New().String()
	unknown.RunID = uuid.New().String()
	if err := s.handleJudgeResult(context.Background(), unknown); err != nil {
		t.Fatalf("unknown submission must be skipped: %v", err)
	}
}

// Acceptance 1 (HTTP level): artifacts carry preview + fileId and the full
// content round-trips through /files/{id}/download-url + /files/{id}/raw
// under the submission visibility rules.
func TestArtifactDownloadEndpoints(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "artifact-owner@hsoj.local")
	_, strangerToken := fixUser(t, s, "artifact-stranger@hsoj.local")
	testdata := contestProblemFixture(t, s, ownerID.String(), "artifact-task", true)

	record := doJSON(t, s, http.MethodPost, "/submissions", ownerToken,
		`{"problemSlug":"artifact-task","language":"python/3","source":"print(2)"}`)
	if record.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", record.Code, record.Body.String())
	}
	var created struct {
		Data struct {
			ID              string `json:"id"`
			CurrentRevision struct {
				JobID string `json:"jobId"`
				RunID string `json:"runId"`
				Cases []struct {
					CaseID    string   `json:"caseId"`
					Verdict   string   `json:"verdictCode"`
					Score     float64  `json:"score"`
					MaxScore  *float64 `json:"maxScore"`
					Artifacts *struct {
						Input  *struct{ FileID string } `json:"input"`
						Output *struct {
							Preview   string `json:"preview"`
							Truncated bool   `json:"truncated"`
							FileID    string `json:"fileId"`
						} `json:"output"`
					} `json:"artifacts"`
				} `json:"cases"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	caseID := testdata.Groups[0].Cases[0].ID.String()
	outputRef := seedJudgeResultArtifact(t, s, ownerID, "artifact-task", created.Data.CurrentRevision.JobID, created.Data.CurrentRevision.RunID, 1, caseID, "output", "3")
	stderrRef := seedJudgeResultArtifact(t, s, ownerID, "artifact-task", created.Data.CurrentRevision.JobID, created.Data.CurrentRevision.RunID, 1, caseID, "stderr", "note")
	if err := s.judgeService.ApplyResult(judge.JobResult{
		JobID: created.Data.CurrentRevision.JobID, RunID: created.Data.CurrentRevision.RunID, Attempt: 1,
		Verdict: "wrong_answer", Score: 0, CaseCount: 1,
		CaseResults: []judge.CaseResult{{
			JobID: created.Data.CurrentRevision.JobID, RunID: created.Data.CurrentRevision.RunID,
			CaseID: caseID, CaseNo: 1, Verdict: "wrong_answer",
			OutputFile: outputRef, StderrFile: stderrRef, Message: "differs", PeakMemoryKB: 512, Sandbox: "isolate",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// /result returns the revision itself as data (no currentRevision nest).
	var resultResponse struct {
		Data struct {
			Cases []struct {
				Verdict   string   `json:"verdictCode"`
				MaxScore  *float64 `json:"maxScore"`
				Artifacts *struct {
					Input *struct {
						FileID  string `json:"fileId"`
						Preview string `json:"preview"`
					} `json:"input"`
					Output *struct {
						Preview   string `json:"preview"`
						Truncated bool   `json:"truncated"`
						FileID    string `json:"fileId"`
					} `json:"output"`
				} `json:"artifacts"`
			} `json:"cases"`
		} `json:"data"`
	}
	record = doJSON(t, s, http.MethodGet, "/submissions/"+created.Data.ID+"/result", ownerToken, "")
	if record.Code != http.StatusOK {
		t.Fatalf("result: %d %s", record.Code, record.Body.String())
	}
	if err := json.Unmarshal(record.Body.Bytes(), &resultResponse); err != nil {
		t.Fatal(err)
	}
	cases := resultResponse.Data.Cases
	if len(cases) != 1 || cases[0].Artifacts == nil || cases[0].Artifacts.Output == nil {
		t.Fatalf("artifacts missing from /result: %s", record.Body.String())
	}
	input := cases[0].Artifacts.Input
	if input == nil || input.Preview != "" || input.FileID != testdata.Groups[0].Cases[0].Input.FileID.String() {
		t.Fatalf("test input must reference the original file without inlining private content: %+v", input)
	}
	// Problem managers download testdata by default; strangers stay gated
	// by the per-file download policy.
	if managed := doJSON(t, s, http.MethodGet, "/personal/files/"+input.FileID+"/raw", ownerToken, ""); managed.Code != http.StatusOK {
		t.Fatalf("owner must download test input by default: %d", managed.Code)
	}
	denied := doJSON(t, s, http.MethodGet, "/personal/files/"+input.FileID+"/raw", strangerToken, "")
	if denied.Code != http.StatusForbidden {
		t.Fatalf("stranger input download must stay policy-gated: %d", denied.Code)
	}
	output := cases[0].Artifacts.Output
	if output.Preview != "" || output.Truncated || output.FileID == "" {
		t.Fatalf("output artifact: %+v", output)
	}
	if cases[0].Verdict != "wrong_answer" || cases[0].MaxScore == nil || *cases[0].MaxScore != 100 {
		t.Fatalf("case scoring fields: %+v", cases[0])
	}

	// download-url hands out a retrievable URL for the submitter only.
	record = doJSON(t, s, http.MethodGet, "/personal/files/"+output.FileID+"/download-url", ownerToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "/personal/files/"+output.FileID+"/raw") {
		t.Fatalf("download-url: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/personal/files/"+output.FileID+"/raw", ownerToken, "")
	if record.Code != http.StatusOK || record.Body.String() != "3" {
		t.Fatalf("raw content: %d %q", record.Code, record.Body.String())
	}
	// Closed-source submission: strangers get 403 on both endpoints.
	record = doJSON(t, s, http.MethodGet, "/personal/files/"+output.FileID+"/download-url", strangerToken, "")
	if record.Code != http.StatusForbidden {
		t.Fatalf("stranger download-url: %d", record.Code)
	}
	record = doJSON(t, s, http.MethodGet, "/personal/files/"+output.FileID+"/raw", strangerToken, "")
	if record.Code != http.StatusForbidden {
		t.Fatalf("stranger raw: %d", record.Code)
	}
}
