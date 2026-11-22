package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	contract "hsoj/api"
	"hsoj/internal/audit"
	"hsoj/internal/platform/config"
)

func sqlAuthAuditServer(t *testing.T) *Server {
	t.Helper()
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{
		DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: 30 * 24 * time.Hour,
		JWTAccessSecret: "auth-audit-access", JWTRefreshSecret: "auth-audit-refresh",
		AuthTrustedProxyCIDRs: []string{"127.0.0.0/8", "::1/128"},
	})
	closeFixture(t, s)
	return s
}

func authHTTP(t *testing.T, s *Server, method, path, body, bearer string, cookie *http.Cookie, remote, forwarded string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = remote
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if forwarded != "" {
		r.Header.Set("X-Forwarded-For", forwarded)
	}
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	return w
}

func TestSQLPerOperationAuditCapturesOutcomeActorAndSafeDetail(t *testing.T) {
	s := sqlAuthAuditServer(t)
	adminID, adminToken := fixUser(t, s, uuid.NewString()+"@request-audit.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	email, password := uuid.NewString()+"@request-audit.test", "private-password-1234"
	response := authHTTP(t, s, http.MethodPost, "/auth/register", fmt.Sprintf(`{"email":%q,"password":%q,"displayName":"Audit user"}`, email, password), "", nil, "127.0.0.1:1000", "192.0.2.77, 203.0.113.9")
	if response.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", response.Code, response.Body.String())
	}
	var envelope struct {
		Data struct {
			User struct {
				ID string `json:"id"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	userID, err := uuid.Parse(envelope.Data.User.ID)
	if err != nil {
		t.Fatalf("registered user id: %v", err)
	}
	operation, ok := contract.Match(http.MethodPost, "/auth/register")
	if !ok {
		t.Fatal("register missing from operation catalog")
	}

	var events []audit.RequestEvent
	var total int
	events, total, err = audit.QueryRequestEvents(t.Context(), s.stateStore.DB, audit.RequestFilter{OperationIDs: []string{operation.OperationID}}, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total < 1 {
		t.Fatal("register request was not logged")
	}
	var registered *audit.RequestEvent
	for i := range events {
		if events[i].RequestID != nil && *events[i].RequestID == response.Header().Get("X-Request-ID") {
			registered = &events[i]
			break
		}
	}
	if registered == nil {
		t.Fatalf("register request ID missing from logs: %#v", events)
	}
	if registered.Type != "POST /auth/register" {
		t.Fatalf("request type = %q, want method and canonical route path", registered.Type)
	}
	if registered.Detail["path"] != "/auth/register" || registered.Detail["status"] != float64(http.StatusCreated) {
		t.Fatalf("request detail did not preserve canonical path and HTTP status: %#v", registered.Detail)
	}
	if registered.ActorID == nil || *registered.ActorID != userID {
		t.Fatalf("register actor = %v, want %s", registered.ActorID, userID)
	}
	if registered.StatusCode == nil || *registered.StatusCode != http.StatusCreated {
		t.Fatalf("statusCode = %v", registered.StatusCode)
	}
	if registered.Detail["ip"] != "203.0.113.9" || registered.Detail["method"] != "POST" || registered.Detail["path"] != "/auth/register" {
		t.Fatalf("request detail = %#v", registered.Detail)
	}
	encoded, _ := json.Marshal(registered)
	if strings.Contains(string(encoded), email) || strings.Contains(string(encoded), password) {
		t.Fatalf("request log leaked credentials: %s", encoded)
	}

	plainID, plainToken := fixUser(t, s, uuid.NewString()+"@request-audit.test")
	userPath := "/admin/users/" + userID.String() + "/password"
	passwordOperation, ok := contract.Match(http.MethodPatch, "/admin/users/{userId}/password")
	if !ok {
		t.Fatal("admin password route missing from operation catalog")
	}
	passwordResponse := authHTTP(t, s, http.MethodPatch, userPath+"?token=private-query-token", `{"newPassword":"private-new-password","reason":"fixture password rotation"}`, plainToken, nil, "127.0.0.1:1004", "")
	if passwordResponse.Code != http.StatusForbidden {
		t.Fatalf("password route without CAPTCHA: %d %s", passwordResponse.Code, passwordResponse.Body.String())
	}
	passwordEvents, _, err := audit.QueryRequestEvents(t.Context(), s.stateStore.DB, audit.RequestFilter{OperationIDs: []string{passwordOperation.OperationID}}, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	var passwordEvent *audit.RequestEvent
	for i := range passwordEvents {
		if passwordEvents[i].RequestID != nil && *passwordEvents[i].RequestID == passwordResponse.Header().Get("X-Request-ID") {
			passwordEvent = &passwordEvents[i]
			break
		}
	}
	if passwordEvent == nil {
		t.Fatal("password operation failure was not audited")
	}
	if passwordEvent.Type != "PATCH /admin/users/{userId}/password" || passwordEvent.Detail["path"] != "/admin/users/{userId}/password" {
		t.Fatalf("templated request path was not canonicalized: %+v", passwordEvent)
	}
	encoded, _ = json.Marshal(passwordEvent)
	for _, secret := range []string{userID.String(), "private-query-token", "private-new-password"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("request audit leaked route values or payload: %s", encoded)
		}
	}

	failed := authHTTP(t, s, http.MethodPost, "/auth/login", fmt.Sprintf(`{"email":%q,"password":"wrong-password"}`, email), "", nil, "127.0.0.1:1001", "")
	if failed.Code != http.StatusUnauthorized {
		t.Fatalf("login failure: %d", failed.Code)
	}
	failureEvents, _, err := audit.QueryRequestEvents(t.Context(), s.stateStore.DB, audit.RequestFilter{OperationIDs: []string{func() string { op, _ := contract.Match(http.MethodPost, "/auth/login"); return op.OperationID }()}, From: &registered.OccurredAt}, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundFailure := false
	for _, event := range failureEvents {
		if event.RequestID != nil && *event.RequestID == failed.Header().Get("X-Request-ID") {
			foundFailure = true
			if event.ActorID != nil || event.StatusCode == nil || *event.StatusCode != http.StatusUnauthorized {
				t.Fatalf("failed login actor/status = %v/%v", event.ActorID, event.StatusCode)
			}
		}
	}
	if !foundFailure {
		t.Fatal("failed login request was not logged")
	}

	logs := authHTTP(t, s, http.MethodGet, "/admin/logs?operationIds="+operation.OperationID, "", adminToken, nil, "127.0.0.1:1002", "")
	if logs.Code != http.StatusOK {
		t.Fatalf("admin logs: %d %s", logs.Code, logs.Body.String())
	}
	clientErrors := authHTTP(t, s, http.MethodGet, "/admin/logs?statusCodes=4xx&from="+registered.OccurredAt.Format(time.RFC3339Nano), "", adminToken, nil, "127.0.0.1:1002", "")
	if clientErrors.Code != http.StatusOK || !strings.Contains(clientErrors.Body.String(), failed.Header().Get("X-Request-ID")) || strings.Contains(clientErrors.Body.String(), response.Header().Get("X-Request-ID")) {
		t.Fatalf("4xx status filter mismatch: %d %s", clientErrors.Code, clientErrors.Body.String())
	}
	exactStatus := authHTTP(t, s, http.MethodGet, "/admin/logs?statusCodes=201&operationIds="+operation.OperationID, "", adminToken, nil, "127.0.0.1:1002", "")
	if exactStatus.Code != http.StatusOK || !strings.Contains(exactStatus.Body.String(), response.Header().Get("X-Request-ID")) {
		t.Fatalf("exact status filter mismatch: %d %s", exactStatus.Code, exactStatus.Body.String())
	}
	if badStatus := authHTTP(t, s, http.MethodGet, "/admin/logs?statusCodes=999", "", adminToken, nil, "127.0.0.1:1002", ""); badStatus.Code != http.StatusBadRequest {
		t.Fatalf("invalid statusCodes must return 400: %d %s", badStatus.Code, badStatus.Body.String())
	}
	if plainID == adminID {
		t.Fatal("fixture users must differ")
	}
	if denied := authHTTP(t, s, http.MethodGet, "/admin/logs", "", plainToken, nil, "127.0.0.1:1003", ""); denied.Code != http.StatusForbidden {
		t.Fatalf("non-admin log access: %d", denied.Code)
	}
}

func TestSQLAuditSettingsUseOptimisticRevisionAndCatalogValidation(t *testing.T) {
	s := sqlAuthAuditServer(t)
	adminID, token := fixUser(t, s, uuid.NewString()+"@audit-settings.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.stateStore.DB.Exec(`UPDATE audit.log_settings SET enabled=enabled || '{"retired_admin_operations":true}'::jsonb WHERE singleton=true`); err != nil {
		t.Fatal(err)
	}
	get := authHTTP(t, s, http.MethodGet, "/admin/logs/settings", "", token, nil, "127.0.0.1:1100", "")
	if get.Code != http.StatusOK {
		t.Fatalf("settings GET: %d %s", get.Code, get.Body.String())
	}
	var settings struct {
		Data struct {
			Catalog    []contract.Operation `json:"catalog"`
			Enabled    map[string]bool      `json:"enabled"`
			RevisionNo int64                `json:"revisionNo"`
		} `json:"data"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Data.RevisionNo < 1 || len(settings.Data.Catalog) == 0 || len(settings.Data.Enabled) == 0 {
		t.Fatalf("settings response: %#v", settings.Data)
	}
	if _, ok := settings.Data.Enabled["retired_admin_operations"]; ok {
		t.Fatal("settings GET returned a retired operation ID")
	}
	unknown := make(map[string]bool, len(settings.Data.Enabled)+1)
	for id, enabled := range settings.Data.Enabled {
		unknown[id] = enabled
	}
	unknown["unknown_client_operation"] = true
	unknownBody, _ := json.Marshal(map[string]any{"catalog": settings.Data.Catalog, "enabled": unknown, "revisionNo": settings.Data.RevisionNo})
	if rejected := authHTTP(t, s, http.MethodPut, "/admin/logs/settings", string(unknownBody), token, nil, "127.0.0.1:1101", ""); rejected.Code != http.StatusBadRequest {
		t.Fatalf("unknown operation status = %d, want 400: %s", rejected.Code, rejected.Body.String())
	}
	settings.Data.Enabled[settings.Data.Catalog[0].OperationID] = !settings.Data.Enabled[settings.Data.Catalog[0].OperationID]
	body, _ := json.Marshal(map[string]any{"catalog": settings.Data.Catalog, "enabled": settings.Data.Enabled, "revisionNo": settings.Data.RevisionNo})
	updated := authHTTP(t, s, http.MethodPut, "/admin/logs/settings", string(body), token, nil, "127.0.0.1:1102", "")
	if updated.Code != http.StatusOK {
		t.Fatalf("settings PUT: %d %s", updated.Code, updated.Body.String())
	}
	var after struct {
		Data struct {
			RevisionNo int64 `json:"revisionNo"`
		} `json:"data"`
	}
	if err := json.Unmarshal(updated.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if after.Data.RevisionNo != settings.Data.RevisionNo+1 {
		t.Fatalf("revisionNo = %d, want %d", after.Data.RevisionNo, settings.Data.RevisionNo+1)
	}
	confirmed := authHTTP(t, s, http.MethodGet, "/admin/logs/settings", "", token, nil, "127.0.0.1:1103", "")
	if confirmed.Code != http.StatusOK {
		t.Fatalf("round-trip settings GET: %d %s", confirmed.Code, confirmed.Body.String())
	}
	var roundTrip struct {
		Data struct {
			Enabled    map[string]bool `json:"enabled"`
			RevisionNo int64           `json:"revisionNo"`
		} `json:"data"`
	}
	if err := json.Unmarshal(confirmed.Body.Bytes(), &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip.Data.RevisionNo != after.Data.RevisionNo || roundTrip.Data.Enabled[settings.Data.Catalog[0].OperationID] != settings.Data.Enabled[settings.Data.Catalog[0].OperationID] {
		t.Fatalf("settings GET/PUT round trip mismatch: %#v", roundTrip.Data)
	}
	if _, ok := roundTrip.Data.Enabled["retired_admin_operations"]; ok {
		t.Fatal("settings round trip retained a retired operation ID")
	}
	stale := authHTTP(t, s, http.MethodPut, "/admin/logs/settings", string(body), token, nil, "127.0.0.1:1103", "")
	if stale.Code != http.StatusConflict {
		t.Fatalf("stale revision status = %d", stale.Code)
	}
}

func installRequestAuditFailure(t *testing.T, db *sql.DB) func() {
	t.Helper()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	fn := "public.fail_request_audit_" + suffix
	trigger := "fail_request_audit_" + suffix
	if _, err := db.Exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test request audit failure'; END $$`, fn)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON audit.request_events FOR EACH ROW EXECUTE FUNCTION %s()`, trigger, fn)); err != nil {
		_, _ = db.Exec(fmt.Sprintf(`DROP FUNCTION %s()`, fn))
		t.Fatal(err)
	}
	return func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON audit.request_events`, trigger))
		_, _ = db.Exec(fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fn))
	}
}

func TestSQLRequestAuditFailureDoesNotChangeResponse(t *testing.T) {
	s := sqlAuthAuditServer(t)
	adminID, token := fixUser(t, s, uuid.NewString()+"@request-audit-failure.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	drop := installRequestAuditFailure(t, s.stateStore.DB)
	defer drop()
	response := authHTTP(t, s, http.MethodGet, "/admin/logs/settings", "", token, nil, "127.0.0.1:1200", "")
	if response.Code != http.StatusOK {
		t.Fatalf("audit failure changed response: %d %s", response.Code, response.Body.String())
	}
}
