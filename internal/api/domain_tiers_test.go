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
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
)

func TestProblemDomainTiersAndExposeHTTP(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	ownerID, ownerToken := registerContentUser(t, s, "prob-owner@example.com")
	memberID, memberToken := registerContentUser(t, s, "prob-member@example.com")
	_, outsiderToken := registerContentUser(t, s, "prob-outsider@example.com")
	adminID, adminToken := registerContentUser(t, s, "prob-admin@example.com")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	team, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "ProbTeam", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.domainService.JoinByUUID(memberID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	// Team member creates a problem inside the team domain via HTTP; the
	// service defaults it to team-visible.
	body := `{"domainId":"` + team.ID.String() + `","slug":"team-only","branches":[{"branch":"en-US","title":"Team only"}],` +
		`"typeCode":"traditional","timeLimitMs":1000,"memoryLimitKb":262144}`
	request := httptest.NewRequest(http.MethodPost, "/problems", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+memberToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated || !strings.Contains(record.Body.String(), `"domainId":"`+team.ID.String()+`"`) {
		t.Fatalf("create team problem: %d %s", record.Code, record.Body.String())
	}
	draft, err := s.problemService.Problem(memberID, "team-only")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(memberID, draft.Slug, draft.CurrentRevisionID, "publish domain fixture"); err != nil {
		t.Fatal(err)
	}

	// Domain members read it; outsiders get 404.
	request = httptest.NewRequest(http.MethodGet, "/problems/team-only", nil)
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("domain member reads team problem: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodGet, "/problems/team-only", nil)
	request.Header.Set("Authorization", "Bearer "+outsiderToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusNotFound {
		t.Fatalf("outsider locked out of team problem: %d", record.Code)
	}

	// Outsiders cannot create problems inside the team domain.
	intruderBody := strings.Replace(body, "team-only", "intruder-task", 1)
	request = httptest.NewRequest(http.MethodPost, "/problems", strings.NewReader(intruderBody))
	request.Header.Set("Authorization", "Bearer "+outsiderToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("outsider create in team domain: %d %s", record.Code, record.Body.String())
	}

	// Platform admin promotes the problem to site-wide visibility.
	request = httptest.NewRequest(http.MethodPost, "/problems/team-only/expose",
		strings.NewReader(`{"exposed":true,"reason":"featured"}`))
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"isGloballyExposed":true`) {
		t.Fatalf("expose problem: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodGet, "/problems/team-only", nil)
	request.Header.Set("Authorization", "Bearer "+outsiderToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("exposed problem readable site-wide: %d", record.Code)
	}
	// Ordinary members cannot expose.
	request = httptest.NewRequest(http.MethodPost, "/problems/team-only/expose",
		strings.NewReader(`{"exposed":false,"reason":"nope"}`))
	request.Header.Set("Authorization", "Bearer "+memberToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("member expose: %d", record.Code)
	}
}

func TestSubmissionDomainGateHTTP(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	ownerID, _ := registerContentUser(t, s, "gate-owner@example.com")
	userID, userToken := registerContentUser(t, s, "gate-user@example.com")
	adminID, adminToken := registerContentUser(t, s, "gate-admin@example.com")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	testdata := contestProblemFixture(t, s, ownerID.String(), "gate-task", problem.VisibilityPublic)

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
	request := httptest.NewRequest(http.MethodPost, "/domains/0/admin/users/batch-permissions",
		strings.NewReader(`{"scope":"global","reason":"cheating wave","updates":[{"userId":"`+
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
	team, err := s.domainService.CreateTeam(teamOwner, domain.TeamInput{Name: "GateTeam", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	teamProblemFixture(t, s, teamOwner, "team-gate-task", problem.VisibilityPublic, team.ID)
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
func teamProblemFixture(t *testing.T, s *Server, ownerID uuid.UUID, slug string, visibility problem.Visibility, domainID uuid.UUID) {
	t.Helper()
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		DomainID: domainID, Slug: slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Team task"}},
		TypeCode: "traditional", Visibility: visibility, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(ownerID, slug, created.CurrentRevision.ID, "publish team fixture"); err != nil {
		t.Fatal(err)
	}
}

// TestHandleJudgeResultSkipsInvalidResults guards the "judge result consumer
// stopped: invalid submission" incident: semantically invalid results must be
// logged and skipped, never stop the consumer.
func TestHandleJudgeResultSkipsInvalidResults(t *testing.T) {
	s := contentTestServer(t)
	ownerID, _ := registerContentUser(t, s, "bad-result-owner@hsoj.local")
	testdata := contestProblemFixture(t, s, ownerID.String(), "bad-result-task", problem.VisibilityPublic)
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
	testdata := contestProblemFixture(t, s, ownerID.String(), "artifact-task", problem.VisibilityPublic)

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
	if err := s.judgeService.ApplyResult(judge.JobResult{
		JobID: created.Data.CurrentRevision.JobID, RunID: created.Data.CurrentRevision.RunID, Attempt: 1,
		Verdict: "wrong_answer", Score: 0, CaseCount: 1,
		CaseResults: []judge.CaseResult{{
			JobID: created.Data.CurrentRevision.JobID, RunID: created.Data.CurrentRevision.RunID,
			CaseID: caseID, CaseNo: 1, Verdict: "wrong_answer",
			Output: "3", Stderr: "note", Message: "differs", PeakMemoryKB: 512, Sandbox: "isolate",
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
	if managed := doJSON(t, s, http.MethodGet, "/files/"+input.FileID+"/raw", ownerToken, ""); managed.Code != http.StatusOK {
		t.Fatalf("owner must download test input by default: %d", managed.Code)
	}
	denied := doJSON(t, s, http.MethodGet, "/files/"+input.FileID+"/raw", strangerToken, "")
	if denied.Code != http.StatusForbidden {
		t.Fatalf("stranger input download must stay policy-gated: %d", denied.Code)
	}
	output := cases[0].Artifacts.Output
	if output.Preview != "3" || output.Truncated || output.FileID == "" {
		t.Fatalf("output artifact: %+v", output)
	}
	if cases[0].Verdict != "wrong_answer" || cases[0].MaxScore == nil || *cases[0].MaxScore != 100 {
		t.Fatalf("case scoring fields: %+v", cases[0])
	}

	// download-url hands out a retrievable URL for the submitter only.
	record = doJSON(t, s, http.MethodGet, "/files/"+output.FileID+"/download-url", ownerToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "/files/"+output.FileID+"/raw") {
		t.Fatalf("download-url: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/files/"+output.FileID+"/raw", ownerToken, "")
	if record.Code != http.StatusOK || record.Body.String() != "3" {
		t.Fatalf("raw content: %d %q", record.Code, record.Body.String())
	}
	// Closed-source submission: strangers get 403 on both endpoints.
	record = doJSON(t, s, http.MethodGet, "/files/"+output.FileID+"/download-url", strangerToken, "")
	if record.Code != http.StatusForbidden {
		t.Fatalf("stranger download-url: %d", record.Code)
	}
	record = doJSON(t, s, http.MethodGet, "/files/"+output.FileID+"/raw", strangerToken, "")
	if record.Code != http.StatusForbidden {
		t.Fatalf("stranger raw: %d", record.Code)
	}
}
