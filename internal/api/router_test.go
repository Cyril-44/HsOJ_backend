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
	req.Header.Set("Authorization", "Bearer "+token)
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
	req = httptest.NewRequest(http.MethodPost, "/auth/profile/revisions/"+history.Data.Items[0].ID+"/restore", strings.NewReader(`{"reason":"restore profile regression"}`))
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
		"slug":"communication-task","branches":[{"branch":"zh-CN","title":"通信题"}],
		"typeCode":"communication","typeConfig":{"interactor":{"text":"#include \"testlib.h\"\nint main(){}"},"communication":{"mode":"dual_source"}},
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

	testdataBody := `{
		"expectedVersion":0,"typeCode":"communication","subtaskMode":false,
		"reason":"publish fixture",
		"groups":[{"name":"defaults","scoringType":"sum","score":100,"cases":[
			{"type":"communication"}
		]}]
	}`
	request = authHeader(httptest.NewRequest(http.MethodPost, "/problems/communication-task/testdata/publish", strings.NewReader(testdataBody)))
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"publishedRevisionId"`) {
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
		Slug: "private-problem", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Private"}}, TypeCode: "traditional",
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
	if _, err := s.problemService.PublishRevision(owner.ID, created.Slug, created.CurrentRevisionID, "publish view fixture"); err != nil {
		t.Fatal(err)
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
	request = httptest.NewRequest(http.MethodPost, "/teams", strings.NewReader(`{"name":"Problem Grant Team"}`))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("create team: %d %s", record.Code, record.Body.String())
	}
	var grantTeam struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &grantTeam); err != nil {
		t.Fatal(err)
	}
	memberBody := fmt.Sprintf(`{"userId":"%s","reason":"grant team membership"}`, teamViewer.ID)
	request = httptest.NewRequest(http.MethodPost, "/teams/"+grantTeam.Data.ID+"/members", strings.NewReader(memberBody))
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("add team member: %d %s", record.Code, record.Body.String())
	}
	teamID, err := uuid.Parse(grantTeam.Data.ID)
	if err != nil {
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

func TestProblemRevisionLifecycleHTTPRegression(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	registerRequest := httptest.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(`{
		"email":"problem-lifecycle@example.com","password":"password1234","displayName":"Lifecycle"
	}`))
	registerRecord := httptest.NewRecorder()
	s.Router().ServeHTTP(registerRecord, registerRequest)
	if registerRecord.Code != http.StatusCreated {
		t.Fatalf("register: status=%d body=%s", registerRecord.Code, registerRecord.Body.String())
	}
	loginRequest := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{
		"email":"problem-lifecycle@example.com","password":"password1234"
	}`))
	loginRecord := httptest.NewRecorder()
	s.Router().ServeHTTP(loginRecord, loginRequest)
	if loginRecord.Code != http.StatusOK {
		t.Fatalf("login: status=%d body=%s", loginRecord.Code, loginRecord.Body.String())
	}
	var loginResponse struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if err := json.Unmarshal(loginRecord.Body.Bytes(), &loginResponse); err != nil {
		t.Fatal(err)
	}
	token := loginResponse.Data.AccessToken

	type revision struct {
		ID            string                     `json:"id"`
		ProblemID     string                     `json:"problemId"`
		RevisionNo    int                        `json:"revisionNo"`
		Visibility    string                     `json:"visibility"`
		TimeLimitMS   int                        `json:"timeLimitMs"`
		MemoryLimitKB int                        `json:"memoryLimitKb"`
		Branches      []problem.LocalizedContent `json:"branches"`
		State         string                     `json:"state"`
	}
	type detail struct {
		ID                uuid.UUID         `json:"id"`
		CurrentRevisionID string            `json:"currentRevisionId"`
		CurrentRevision   revision          `json:"currentRevision"`
		Revisions         []revision        `json:"revisions"`
		Grants            []json.RawMessage `json:"grants"`
	}
	do := func(method, path, body string) (*httptest.ResponseRecorder, detail) {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		var response struct {
			Data detail `json:"data"`
		}
		if record.Code >= 200 && record.Code < 300 {
			if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
				t.Fatalf("%s %s decode: %v body=%s", method, path, err, record.Body.String())
			}
		}
		return record, response.Data
	}

	record, _ := do(http.MethodGet, "/problem-banks", "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"slug":"main"`) {
		t.Fatalf("problem banks bootstrap check: status=%d body=%s", record.Code, record.Body.String())
	}
	record, _ = do(http.MethodGet, "/problem-types", "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"code":"traditional"`) {
		t.Fatalf("problem types bootstrap check: status=%d body=%s", record.Code, record.Body.String())
	}

	record, created := do(http.MethodPost, "/problems", `{
		"slug":"lifecycle-problem","branches":[{"branch":"zh-CN","title":"第一版"}],
		"statement":"初始描述","typeCode":"traditional","typeConfig":{},
		"visibility":"private","timeLimitMs":1000,"memoryLimitKb":262144
	}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("create problem: status=%d body=%s", record.Code, record.Body.String())
	}
	if created.CurrentRevision.ID == uuid.Nil.String() || created.CurrentRevision.RevisionNo != 1 {
		t.Fatalf("create did not return persistent revision 1: %#v", created)
	}
	if created.CurrentRevisionID != created.CurrentRevision.ID || created.ID == uuid.Nil {
		t.Fatalf("create current pointer mismatch: %#v", created)
	}
	if created.Grants == nil || len(created.Grants) != 0 {
		t.Fatalf("create grants must be an empty array, got %#v", created.Grants)
	}
	if len(created.CurrentRevision.Branches) != 1 || created.CurrentRevision.Branches[0].Branch != "zh-CN" {
		t.Fatalf("create locale was not preserved exactly: %#v", created.CurrentRevision.Branches)
	}

	record, updated := do(http.MethodPatch, "/problems/lifecycle-problem", `{
		"branches":[
			{"branch":"zh-CN","title":"第二版","statement":"第二版描述"},
			{"branch":"en-US","title":"Version 2","statement":"Second statement"}
		]
	}`)
	if record.Code != http.StatusOK {
		t.Fatalf("first patch: status=%d body=%s", record.Code, record.Body.String())
	}
	if updated.CurrentRevision.RevisionNo != 2 || updated.CurrentRevision.ID == uuid.Nil.String() ||
		updated.CurrentRevisionID != updated.CurrentRevision.ID {
		t.Fatalf("first patch did not create and point to revision 2: %#v", updated)
	}
	if updated.CurrentRevision.Visibility != "private" || updated.CurrentRevision.TimeLimitMS != 1000 ||
		updated.CurrentRevision.MemoryLimitKB != 262144 || updated.CurrentRevision.Branches[0].Branch != "zh-CN" ||
		updated.CurrentRevision.Branches[1].Branch != "en-US" {
		t.Fatalf("first patch did not inherit and preserve current values: %#v", updated.CurrentRevision)
	}

	publishBody := fmt.Sprintf(`{"revisionId":%q,"reason":"publish regression revision"}`, updated.CurrentRevision.ID)
	record, published := do(http.MethodPost, "/problems/lifecycle-problem/publish", publishBody)
	if record.Code != http.StatusOK || published.CurrentRevision.RevisionNo != 3 ||
		published.CurrentRevision.State != "active" || published.CurrentRevision.ID == uuid.Nil.String() ||
		published.CurrentRevisionID != published.CurrentRevision.ID {
		t.Fatalf("publish revision 2: status=%d body=%s", record.Code, record.Body.String())
	}

	record, _ = do(http.MethodPost, "/problems/lifecycle-problem/publish", `{"revisionId":"00000000-0000-0000-0000-000000000000","reason":"invalid"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("zero revision UUID was accepted: status=%d body=%s", record.Code, record.Body.String())
	}

	record, activePatch := do(http.MethodPatch, "/problems/lifecycle-problem", `{
		"visibility":"public","timeLimitMs":3000,"memoryLimitKb":524288,
		"branches":[
			{"branch":"zh-CN","title":"第三版","statement":"第三版新描述","inputSpec":"新输入","outputSpec":"新输出"},
			{"branch":"en-US","title":"Version 3","statement":"Third statement"}
		]
	}`)
	if record.Code != http.StatusOK || activePatch.CurrentRevision.RevisionNo != 4 ||
		activePatch.CurrentRevision.ID == uuid.Nil.String() || activePatch.CurrentRevisionID != activePatch.CurrentRevision.ID {
		t.Fatalf("patch after publish: status=%d body=%s", record.Code, record.Body.String())
	}
	current := activePatch.CurrentRevision
	if current.State != "draft" || current.Visibility != "public" || current.TimeLimitMS != 3000 ||
		current.MemoryLimitKB != 524288 || current.Branches[0].Title != "第三版" ||
		current.Branches[0].Statement != "第三版新描述" || current.Branches[0].Branch != "zh-CN" ||
		current.Branches[1].Branch != "en-US" {
		t.Fatalf("patch after publish lost requested changes: %#v", current)
	}

	record, nextPatch := do(http.MethodPatch, "/problems/lifecycle-problem", `{
		"branches":[{"branch":"zh-CN","title":"第四版","statement":"第四版描述"}]
	}`)
	if record.Code != http.StatusOK || nextPatch.CurrentRevision.RevisionNo != 5 ||
		nextPatch.CurrentRevision.State != "draft" || nextPatch.CurrentRevisionID != nextPatch.CurrentRevision.ID {
		t.Fatalf("active repeated patch: status=%d body=%s", record.Code, record.Body.String())
	}

	restorePath := "/problems/lifecycle-problem/revisions/" + activePatch.CurrentRevision.ID + "/restore"
	record, restored := do(http.MethodPost, restorePath, `{"reason":"restore lifecycle regression"}`)
	if record.Code != http.StatusOK || restored.CurrentRevision.RevisionNo != 6 ||
		restored.CurrentRevision.State != "draft" || restored.CurrentRevisionID != restored.CurrentRevision.ID ||
		restored.CurrentRevision.Branches[0].Title != "第三版" {
		t.Fatalf("restore historical revision: status=%d body=%s", record.Code, record.Body.String())
	}

	record, fetched := do(http.MethodGet, "/problems/lifecycle-problem", "")
	if record.Code != http.StatusOK || fetched.CurrentRevisionID != fetched.CurrentRevision.ID ||
		fetched.CurrentRevision.ID != restored.CurrentRevision.ID || fetched.CurrentRevision.State != "draft" {
		t.Fatalf("GET after lifecycle mutations: status=%d body=%s", record.Code, record.Body.String())
	}
	seen := map[string]bool{}
	previous := len(fetched.Revisions) + 1
	for _, item := range fetched.Revisions {
		if item.ID == uuid.Nil.String() || seen[item.ID] {
			t.Fatalf("invalid or duplicate revision ID: %#v", item)
		}
		if item.RevisionNo >= previous {
			t.Fatalf("revisions are not in descending order: %#v", fetched.Revisions)
		}
		seen[item.ID] = true
		previous = item.RevisionNo
	}

	// 分支名为自由命名：路径分隔符拒绝 + 超长拒绝 + 自定义名合法。
	record, _ = do(http.MethodPost, "/problems", `{
		"slug":"bad-branch","branches":[{"branch":"a/b","title":"Path separator"}],"typeCode":"traditional",
		"visibility":"private","timeLimitMs":1000,"memoryLimitKb":262144
	}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("branch with path separator was accepted: status=%d body=%s", record.Code, record.Body.String())
	}
	longBranch := strings.Repeat("长", 65)
	record, _ = do(http.MethodPost, "/problems", `{
		"slug":"long-branch","branches":[{"branch":"`+longBranch+`","title":"Too long"}],"typeCode":"traditional",
		"visibility":"private","timeLimitMs":1000,"memoryLimitKb":262144
	}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("overlong branch name was accepted: status=%d body=%s", record.Code, record.Body.String())
	}
	record, created2 := do(http.MethodPost, "/problems", `{
		"slug":"named-branch","branches":[{"branch":"AI-中译英-20260930","title":"自定义分支"}],"typeCode":"traditional",
		"visibility":"private","timeLimitMs":1000,"memoryLimitKb":262144
	}`)
	if record.Code != http.StatusCreated || len(created2.CurrentRevision.Branches) != 1 ||
		created2.CurrentRevision.Branches[0].Branch != "AI-中译英-20260930" {
		t.Fatalf("custom branch name rejected: status=%d body=%s", record.Code, record.Body.String())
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
		Languages:  []problem.ProblemLanguage{{Language: "python", Version: "3"}},
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(owner.ID, "submission-task", created.CurrentRevision.ID, "publish submission fixture"); err != nil {
		t.Fatal(err)
	}
	publishedTestdata := publishTestdataFixture(t, s, owner.ID, "submission-task", "traditional", []problem.DraftGroup{{
		Name: "samples", ScoringType: "sum", Score: 100,
		Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}},
	}})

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
		"problemSlug":"submission-task","language":"python/3","source":"print(2)"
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
		Languages:  []problem.ProblemLanguage{{Language: "python", Version: "3"}},
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(owner.ID, "team-task", created.CurrentRevision.ID, "publish team fixture"); err != nil {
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
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "team-secret()") ||
		!strings.Contains(record.Body.String(), `"codePermission":"team"`) {
		t.Fatalf("team member cannot read internal submission: %d %s", record.Code, record.Body.String())
	}
}

func TestRevisionAuthorAndReasonMetadataRegression(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	user, token, err := s.auth.Register("revision-metadata@example.com", "password1234", "Metadata")
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, request)
		return record
	}

	record := do(http.MethodPatch, "/auth/profile", `{
		"displayName":"Metadata Updated","bio":"metadata bio","reason":"profile update regression"
	}`)
	if record.Code != http.StatusOK {
		t.Fatalf("profile update reason: status=%d body=%s", record.Code, record.Body.String())
	}
	var profileRevision struct {
		Data struct {
			ChangedBy string `json:"changedBy"`
			Reason    string `json:"reason"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &profileRevision); err != nil {
		t.Fatal(err)
	}
	if profileRevision.Data.ChangedBy != user.ID.String() || profileRevision.Data.Reason != "profile update regression" {
		t.Fatalf("profile revision metadata missing: %#v", profileRevision.Data)
	}

	record = do(http.MethodPost, "/problems", `{
		"slug":"metadata-problem","branches":[{"branch":"zh-CN","title":"Metadata"}],"typeCode":"traditional",
		"visibility":"private","timeLimitMs":1000,"memoryLimitKb":262144,
		"reason":"problem creation regression"
		,"languages":[{"language":"python","version":"3"}]
	}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("problem create reason: status=%d body=%s", record.Code, record.Body.String())
	}
	var created struct {
		Data struct {
			CurrentRevision struct {
				ID        string `json:"id"`
				CreatedBy string `json:"createdBy"`
				Reason    string `json:"reason"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Data.CurrentRevision.CreatedBy != user.ID.String() ||
		created.Data.CurrentRevision.Reason != "problem creation regression" {
		t.Fatalf("problem revision metadata missing: %#v", created.Data.CurrentRevision)
	}

	record = do(http.MethodPatch, "/problems/metadata-problem", `{
		"timeLimitMs":2000,"reason":"problem patch regression"
	}`)
	if record.Code != http.StatusOK {
		t.Fatalf("problem patch reason: status=%d body=%s", record.Code, record.Body.String())
	}
	var patched struct {
		Data struct {
			CurrentRevision struct {
				ID        string `json:"id"`
				CreatedBy string `json:"createdBy"`
				Reason    string `json:"reason"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &patched); err != nil {
		t.Fatal(err)
	}
	if patched.Data.CurrentRevision.ID == created.Data.CurrentRevision.ID ||
		patched.Data.CurrentRevision.CreatedBy != user.ID.String() ||
		patched.Data.CurrentRevision.Reason != "problem patch regression" {
		t.Fatalf("patched problem revision metadata missing: %#v", patched.Data.CurrentRevision)
	}

	publishBody := fmt.Sprintf(`{"revisionId":%q,"reason":"problem publish regression"}`, patched.Data.CurrentRevision.ID)
	record = do(http.MethodPost, "/problems/metadata-problem/publish", publishBody)
	if record.Code != http.StatusOK {
		t.Fatalf("problem publish reason: status=%d body=%s", record.Code, record.Body.String())
	}
	var published struct {
		Data struct {
			CurrentRevision struct {
				CreatedBy string `json:"createdBy"`
				Reason    string `json:"reason"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &published); err != nil {
		t.Fatal(err)
	}
	if published.Data.CurrentRevision.CreatedBy != user.ID.String() ||
		published.Data.CurrentRevision.Reason != "problem publish regression" {
		t.Fatalf("published problem revision metadata missing: %#v", published.Data.CurrentRevision)
	}

	testdataBody := `{
		"expectedVersion":0,"typeCode":"traditional","subtaskMode":false,
		"reason":"testdata publish regression",
		"groups":[{"name":"samples","scoringType":"sum","score":100,
			"cases":[{"type":"traditional","input":{"text":"1"},"expectedOutput":{"text":"2"}}]}]
	}`
	record = do(http.MethodPost, "/problems/metadata-problem/testdata/publish", testdataBody)
	if record.Code != http.StatusOK {
		t.Fatalf("testdata publish reason: status=%d body=%s", record.Code, record.Body.String())
	}
	var published2 struct {
		Data struct {
			Draft struct {
				Version   int    `json:"version"`
				Reason    string `json:"reason"`
				UpdatedBy string `json:"updatedBy"`
			} `json:"draft"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &published2); err != nil {
		t.Fatal(err)
	}
	if published2.Data.Draft.UpdatedBy != user.ID.String() || published2.Data.Draft.Reason != "testdata publish regression" {
		t.Fatalf("testdata draft metadata missing: %#v", published2.Data.Draft)
	}

	record = do(http.MethodPost, "/submissions", `{
		"problemSlug":"metadata-problem","language":"python/3","source":"print(2)",
		"reason":"submission regression"
	}`)
	if record.Code != http.StatusAccepted {
		t.Fatalf("submission reason: status=%d body=%s", record.Code, record.Body.String())
	}
	var submission struct {
		Data struct {
			ID              string `json:"id"`
			CurrentRevision struct {
				RequestedBy string `json:"requestedBy"`
				Reason      string `json:"reason"`
			} `json:"currentRevision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &submission); err != nil {
		t.Fatal(err)
	}
	if submission.Data.CurrentRevision.RequestedBy != user.ID.String() ||
		submission.Data.CurrentRevision.Reason != "submission regression" {
		t.Fatalf("submission revision metadata missing: %#v", submission.Data.CurrentRevision)
	}

	record = do(http.MethodPost, "/submissions/"+submission.Data.ID+"/rejudge", `{
		"reason":"rejudge regression"
	}`)
	if record.Code != http.StatusAccepted {
		t.Fatalf("rejudge reason: status=%d body=%s", record.Code, record.Body.String())
	}
	if !strings.Contains(record.Body.String(), `"requestedBy":"`+user.ID.String()+`"`) ||
		!strings.Contains(record.Body.String(), `"reason":"rejudge regression"`) {
		t.Fatalf("rejudge revision metadata missing: %s", record.Body.String())
	}
}
