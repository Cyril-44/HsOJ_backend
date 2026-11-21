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
		RecaptchaEnabled: true, RecaptchaV2SecretKey: "secret", RecaptchaV3SecretKey: "secret",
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
	req = httptest.NewRequest(http.MethodGet, "/personal/profile/revisions", nil)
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
	request := httptest.NewRequest(http.MethodPatch, "/personal/preferences", strings.NewReader(`{"defaultCodeOpen":true}`))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Idempotency-Key", "preferences-once")
	record := httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("first preference write: %d %s", record.Code, record.Body.String())
	}
	first := record.Body.String()
	request = httptest.NewRequest(http.MethodPatch, "/personal/preferences", strings.NewReader(`{"defaultCodeOpen":true}`))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Idempotency-Key", "preferences-once")
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || record.Body.String() != first || record.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("idempotent replay: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPatch, "/personal/preferences", strings.NewReader(`{"preferredLocale":"en-US"}`))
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
	req := httptest.NewRequest(http.MethodPatch, "/personal/profile", strings.NewReader(`{"displayName":"Updated","bio":"Public bio","signature":"personal signature"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("profile update status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/users/"+u.ID.String()+"/profile", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("public profile status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Data struct {
			DisplayName string `json:"displayName"`
			Bio         string `json:"bio"`
			Signature   string `json:"signature"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.DisplayName != "Updated" || response.Data.Bio != "Public bio" ||
		response.Data.Signature != "personal signature" {
		t.Fatalf("unexpected public response: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"email"`) {
		t.Fatalf("public profile exposed private account data: %s", rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/personal/profile/revisions", nil)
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
	req = httptest.NewRequest(http.MethodPost, "/personal/profile/revisions/"+history.Data.Items[0].ID+"/restore", strings.NewReader(`{"reason":"restore profile regression"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"signature":"personal signature"`) {
		t.Fatalf("profile restore status=%d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/users/"+u.ID.String()+"/profile", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()

	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner private profile status=%d body=%s", rec.Code, rec.Body.String())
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
	req := httptest.NewRequest(http.MethodPatch, "/personal/preferences", strings.NewReader(`{"preferredLocale":"en-US"}`))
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

func TestSubmissionHistoryResultAndPermissions(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	owner, token, err := s.auth.Register("submission-owner@example.com", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.problemService.CreateProblem(owner.ID, problem.ProblemInput{
		Slug: "submission-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Submission"}}, TypeCode: "traditional",
		Languages: []problem.ProblemLanguage{{Language: "python", Version: "3"}},
		Grants:    []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, owner.ID, "submission-task", created.CurrentRevision.ID, "publish submission fixture"); err != nil {
		t.Fatal(err)
	}
	publishedTestdata := publishTestdataFixture(t, s, owner.ID, "submission-task", "traditional", []problem.DraftGroup{{
		Name: "samples", ScoringType: "sum", Score: 100,
		Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}},
	}})

	var request *http.Request
	var record *httptest.ResponseRecorder
	request = httptest.NewRequest(http.MethodPatch, "/personal/preferences", strings.NewReader(`{"defaultCodeOpen":true}`))
	request.Header.Set("Authorization", "Bearer "+token)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"defaultCodeOpen":true`) {
		t.Fatalf("default open-source preference: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "/submissions", strings.NewReader(`{
		"problemSlug":"submission-task","language":"python/3","source":"print(2)","isPublic":true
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
	request = httptest.NewRequest(http.MethodGet, "/submissions?scope=public", nil)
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
			Verdict: "Accepted", Score: 100,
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
		Slug: "team-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Team task"}}, TypeCode: "traditional",
		Languages: []problem.ProblemLanguage{{Language: "python", Version: "3"}},
		Grants:    []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, owner.ID, "team-task", created.CurrentRevision.ID, "publish team fixture"); err != nil {
		t.Fatal(err)
	}
	publishTestdataFixture(t, s, owner.ID, "team-task", "traditional", []problem.DraftGroup{{
		Name: "samples", ScoringType: "sum", Score: 100,
		Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}},
	}})
	teamID, err := uuid.Parse(team.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	openSource := false
	submission, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{
		Actor: owner.ID, TeamID: teamID, ProblemSlug: "team-task", Language: "python/3",
		SourceText: "team-secret()", OpenSource: &openSource,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodGet, "/submissions/"+submission.ID.String(), nil)
	request.Header.Set("Authorization", "Bearer "+peerToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden || strings.Contains(record.Body.String(), "team-secret()") {
		t.Fatalf("team membership exposed a private submission: %d %s", record.Code, record.Body.String())
	}
}
