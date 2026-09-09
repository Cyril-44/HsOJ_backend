package api

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRegisterAndProtectedMe(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	body := `{"email":"a@example.com","password":"password1234","displayName":"A"}`
	req := httptest.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestReadOnlyAuthRoutesDoNotRequireCaptcha(t *testing.T) {
	s := New(config.Config{
		AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour,
		JWTAccessSecret: "a", JWTRefreshSecret: "r",
		RecaptchaEnabled: true, RecaptchaSecretKey: "secret",
		RecaptchaVerifyURL: "http://127.0.0.1:1/unused",
	})
	_, token, err := s.auth.Register("reads@example.com", "password1234", "Reads")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated read status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/auth/profile/revisions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("profile history read status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestIdempotencyKeyReplaysExactWrite(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	_, token, err := s.auth.Register("idempotency@example.com", "password1234", "Idempotent")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPatch, "/auth/preferences", strings.NewReader(`{"defaultCodeOpen":true}`))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Idempotency-Key", "preferences-once")
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("first preference write: %d %s", record.Code, record.Body.String())
	}
	first := record.Body.String()
	request = httptest.NewRequest(http.MethodPatch, "/auth/preferences", strings.NewReader(`{"defaultCodeOpen":true}`))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Idempotency-Key", "preferences-once")
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || record.Body.String() != first || record.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("idempotent replay: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPatch, "/auth/preferences", strings.NewReader(`{"preferredLocale":"en-US"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Idempotency-Key", "preferences-once")
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusConflict {
		t.Fatalf("key reuse with different body: %d %s", record.Code, record.Body.String())
	}
}

func TestProfileEndpoints(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	u, token, err := s.auth.Register("profile@example.com", "password1234", "Original")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/auth/profile", strings.NewReader(`{"displayName":"Updated","bio":"Public bio","signature":"personal signature"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("profile update status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/users/"+u.ID.String()+"/profile", nil)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("public profile status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Data struct {
			DisplayName       string `json:"displayName"`
			Bio               string `json:"bio"`
			Signature         string `json:"signature"`
			ProfileVisibility string `json:"profileVisibility"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.DisplayName != "Updated" || response.Data.Bio != "Public bio" ||
		response.Data.Signature != "personal signature" || response.Data.ProfileVisibility != "public" {
		t.Fatalf("unexpected public response: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"email"`) {
		t.Fatalf("public profile exposed private account data: %s", rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/auth/profile/revisions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("profile history status=%d body=%s", rec.Code, rec.Body.String())
	}
	var history struct {
		Data struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &history); err != nil || len(history.Data.Items) != 2 {
		t.Fatalf("unexpected profile history: %s (%v)", rec.Body.String(), err)
	}
	req = httptest.NewRequest(http.MethodPost, "/auth/profile/revisions/"+history.Data.Items[0].ID+"/restore", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"signature":"personal signature"`) {
		t.Fatalf("profile restore status=%d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPatch, "/auth/profile", strings.NewReader(`{"profileVisibility":"private"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("private visibility update status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/users/"+u.ID.String()+"/profile", nil)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anonymous private profile status=%d body=%s", rec.Code, rec.Body.String())
	}
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner private profile status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPreferenceAndSecurityEndpoints(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	u, token, err := s.auth.Register("security@example.com", "password1234", "Security")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/auth/preferences", strings.NewReader(`{"preferredLocale":"en-US"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"preferredLocale":"en-US"`) {
		t.Fatalf("preferences status=%d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPatch, "/auth/email", strings.NewReader(`{"currentPassword":"wrong","newEmail":"changed@example.com"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPatch, "/auth/email", strings.NewReader(`{"currentPassword":"password1234","newEmail":"changed@example.com"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", "test")
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"email":"changed@example.com"`) {
		t.Fatalf("email change status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(rec.Result().Cookies()) == 0 {
		t.Fatal("security change should rotate the refresh cookie")
	}

	req = httptest.NewRequest(http.MethodPatch, "/auth/password", strings.NewReader(`{"currentPassword":"password1234","newPassword":"new-password-1234"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("password change status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, err := s.auth.Login("changed@example.com", "new-password-1234"); err != nil {
		t.Fatalf("new credentials rejected: %v", err)
	}
	if u.Email != "security@example.com" {
		t.Fatal("service test mutation leaked into the original user value")
	}
}

func TestProblemBankTypeRevisionAndTestdataEndpoints(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	_, token, err := s.auth.Register("problem-owner@example.com", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	authHeader := func(request *http.Request) *http.Request {
		request.Header.Set("Authorization", "Bearer "+token)
		return request
	}

	request := authHeader(httptest.NewRequest(http.MethodGet, "/problem-types", nil))
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"communication"`) ||
		!strings.Contains(record.Body.String(), `"output_only"`) {
		t.Fatalf("problem types response: %d %s", record.Code, record.Body.String())
	}

	request = authHeader(httptest.NewRequest(http.MethodGet, "/problem-banks", nil))
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"slug":"main"`) ||
		!strings.Contains(record.Body.String(), `"kind":"local"`) {
		t.Fatalf("problem banks response: %d %s", record.Code, record.Body.String())
	}

	body := `{
		"slug":"communication-task","locale":"zh-CN","title":"通信题",
		"typeCode":"communication","typeConfig":{"participants":2},
		"visibility":"private","timeLimitMs":2000,"memoryLimitKb":262144
	}`
	request = authHeader(httptest.NewRequest(http.MethodPost, "/problems", strings.NewReader(body)))
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated || !strings.Contains(record.Body.String(), `"revisionNo":1`) {
		t.Fatalf("create problem: %d %s", record.Code, record.Body.String())
	}
	var created struct {
		Data struct {
			CurrentRevision struct {
				ID string `json:"id"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	testdataBody := fmt.Sprintf(`{
		"problemRevisionId":%q,
		"groups":[{"name":"defaults","scoreWeight":2,"cases":[
			{"type":"communication","config":{"role":"server"}}
		]}]
	}`, created.Data.CurrentRevision.ID)
	request = authHeader(httptest.NewRequest(http.MethodPost, "/problems/communication-task/testdata-revisions", strings.NewReader(testdataBody)))
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated || !strings.Contains(record.Body.String(), `"cases":[`) {
		t.Fatalf("create testdata: %d %s", record.Code, record.Body.String())
	}
	var testdata struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &testdata); err != nil {
		t.Fatal(err)
	}
	request = authHeader(httptest.NewRequest(http.MethodPost, "/problems/communication-task/testdata-revisions/"+testdata.Data.ID+"/publish", strings.NewReader(`{"reason":"publish fixture"}`)))
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"publishedAt"`) {
		t.Fatalf("publish testdata: %d %s", record.Code, record.Body.String())
	}

	request = authHeader(httptest.NewRequest(http.MethodPatch, "/problems/communication-task", strings.NewReader(`{"timeLimitMs":3000}`)))
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"timeLimitMs":3000`) {
		t.Fatalf("update problem: %d %s", record.Code, record.Body.String())
	}
}

func TestProblemResourcePermissions(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	owner, ownerToken, err := s.auth.Register("problem-admin@example.com", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	viewer, viewerToken, err := s.auth.Register("problem-viewer@example.com", "password1234", "Viewer")
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.problemService.CreateProblem(owner.ID, problem.ProblemInput{
		Slug: "private-problem", Locale: "en-US", Title: "Private", TypeCode: "traditional",
		Visibility: problem.VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/problems/private-problem", nil)
	request.Header.Set("Authorization", "Bearer "+viewerToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusNotFound {
		t.Fatalf("private problem leaked: %d %s", record.Code, record.Body.String())
	}

	grantBody := fmt.Sprintf(`{"subjectKind":"user","subjectId":%q,"permission":"view","effect":"allow","reason":"grant viewer"}`, viewer.ID)
	request = httptest.NewRequest(http.MethodPost, "/problems/private-problem/grants", strings.NewReader(grantBody))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("create grant: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodGet, "/problems/private-problem", nil)
	request.Header.Set("Authorization", "Bearer "+viewerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), created.Slug) {
		t.Fatalf("viewer could not read granted problem: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPatch, "/problems/private-problem", strings.NewReader(`{"timeLimitMs":4000}`))
	request.Header.Set("Authorization", "Bearer "+viewerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("viewer unexpectedly edited problem: %d %s", record.Code, record.Body.String())
	}

	teamViewer, teamToken, err := s.auth.Register("problem-team@example.com", "password1234", "Team")
	if err != nil {
		t.Fatal(err)
	}
	teamID := uuid.New()
	if err := s.auth.AddTeamMember(teamID, teamViewer.ID); err != nil {
		t.Fatal(err)
	}
	grantBody = fmt.Sprintf(`{"subjectKind":"team","subjectId":%q,"permission":"edit","effect":"allow","reason":"grant team editor"}`, teamID)
	request = httptest.NewRequest(http.MethodPost, "/problems/private-problem/grants", strings.NewReader(grantBody))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("create team grant: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPatch, "/problems/private-problem", strings.NewReader(`{"timeLimitMs":5000}`))
	request.Header.Set("Authorization", "Bearer "+teamToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"timeLimitMs":5000`) {
		t.Fatalf("team editor could not edit problem: %d %s", record.Code, record.Body.String())
	}
}

func TestSubmissionHistoryResultAndPermissions(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	owner, token, err := s.auth.Register("submission-owner@example.com", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.problemService.CreateProblem(owner.ID, problem.ProblemInput{
		Slug: "submission-task", Locale: "en-US", Title: "Submission", TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	published, err := s.problemService.PublishRevision(owner.ID, "submission-task", created.CurrentRevision.ID)
	if err != nil {
		t.Fatal(err)
	}
	testdata, err := s.problemService.CreateTestData(owner.ID, "submission-task", problem.TestDataInput{
		ProblemRevisionID: &published.CurrentRevision.ID,
		Groups: []problem.GroupInput{{
			Name: "samples", Cases: []problem.CaseInput{{
				Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"},
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishedTestdata, err := s.problemService.PublishTestData(owner.ID, "submission-task", testdata.ID.String())
	if err != nil {
		t.Fatal(err)
	}

	var request *http.Request
	var record *httptest.ResponseRecorder
	request = httptest.NewRequest(http.MethodPatch, "/auth/preferences", strings.NewReader(`{"defaultCodeOpen":true}`))
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"defaultCodeOpen":true`) {
		t.Fatalf("default open-source preference: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "/submissions", strings.NewReader(`{
		"problemSlug":"submission-task","language":"python3","source":"print(2)"
	}`))
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusAccepted || !strings.Contains(record.Body.String(), `"source":"print(2)"`) {
		t.Fatalf("create submission: %d %s", record.Code, record.Body.String())
	}
	var submission struct {
		Data struct {
			ID              string `json:"id"`
			CurrentRevision struct {
				JobID string `json:"jobId"`
				RunID string `json:"runId"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &submission); err != nil {
		t.Fatal(err)
	}

	_, otherToken, err := s.auth.Register("submission-other@example.com", "password1234", "Other")
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodGet, "/submissions", nil)
	request.Header.Set("Authorization", "Bearer "+otherToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), submission.Data.ID) {
		t.Fatalf("open submission list: %d %s", record.Code, record.Body.String())
	}

	err = s.judgeService.ApplyResult(judge.JobResult{
		JobID: submission.Data.CurrentRevision.JobID, RunID: submission.Data.CurrentRevision.RunID, Attempt: 1,
		Verdict: "Accepted", Score: 100, CaseCount: 1, TotalTimeMS: 5, PeakMemoryKB: 128,
		CaseResults: []judge.CaseResult{{
			JobID: submission.Data.CurrentRevision.JobID, RunID: submission.Data.CurrentRevision.RunID,
			CaseID: publishedTestdata.Groups[0].Cases[0].ID.String(), CaseNo: 1,
			Status: "done", Verdict: "Accepted", Score: 100,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodGet, "/submissions/"+submission.Data.ID+"/result", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"verdict":"accepted"`) ||
		!strings.Contains(record.Body.String(), `"caseNo":1`) {
		t.Fatalf("submission result: %d %s", record.Code, record.Body.String())
	}

	request = httptest.NewRequest(http.MethodPost, "/submissions/"+submission.Data.ID+"/rejudge", strings.NewReader(`{"reason":"verify rejudge history"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusAccepted || !strings.Contains(record.Body.String(), `"revisionNo":2`) {
		t.Fatalf("rejudge submission: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodGet, "/submissions/"+submission.Data.ID+"/revisions", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"trigger":"rejudge"`) {
		t.Fatalf("submission revision history: %d %s", record.Code, record.Body.String())
	}
}

func TestTeamSubmissionInternalSourceAccess(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	owner, ownerToken, err := s.auth.Register("team-submit-owner@example.com", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	peer, peerToken, err := s.auth.Register("team-submit-peer@example.com", "password1234", "Peer")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/teams", strings.NewReader(`{"name":"Judge Team"}`))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("create team: %d %s", record.Code, record.Body.String())
	}
	var team struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &team); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"userId":"%s","reason":"add judge team member"}`, peer.ID)
	request = httptest.NewRequest(http.MethodPost, "/teams/"+team.Data.ID+"/members", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated || !strings.Contains(record.Body.String(), peer.ID.String()) {
		t.Fatalf("add team member: %d %s", record.Code, record.Body.String())
	}

	created, err := s.problemService.CreateProblem(owner.ID, problem.ProblemInput{
		Slug: "team-task", Locale: "en-US", Title: "Team task", TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	published, err := s.problemService.PublishRevision(owner.ID, "team-task", created.CurrentRevision.ID)
	if err != nil {
		t.Fatal(err)
	}
	testdata, err := s.problemService.CreateTestData(owner.ID, "team-task", problem.TestDataInput{
		ProblemRevisionID: &published.CurrentRevision.ID,
		Groups: []problem.GroupInput{{Name: "samples", Cases: []problem.CaseInput{{
			Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishTestData(owner.ID, "team-task", testdata.ID.String()); err != nil {
		t.Fatal(err)
	}
	teamID, err := uuid.Parse(team.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	openSource := false
	submission, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{
		Actor: owner.ID, TeamID: teamID, ProblemSlug: "team-task", Language: "python3",
		SourceText: "team-secret()", OpenSource: &openSource,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodGet, "/submissions/"+submission.ID.String(), nil)
	request.Header.Set("Authorization", "Bearer "+peerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "team-secret()") ||
		!strings.Contains(record.Body.String(), `"codePermission":"team"`) {
		t.Fatalf("team member cannot read internal submission: %d %s", record.Code, record.Body.String())
	}
}
