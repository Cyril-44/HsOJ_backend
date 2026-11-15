package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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

func authResponseData(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response: %v: %s", err, response.Body.String())
	}
	return envelope.Data
}

func issuedRefreshCookie(t *testing.T, response *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "refresh_token" && cookie.MaxAge > 0 {
			return cookie
		}
	}
	t.Fatalf("refresh cookie missing: %#v", response.Result().Cookies())
	return nil
}

func authEventsSince(t *testing.T, s *Server, since time.Time) []audit.Event {
	t.Helper()
	events, _ := s.auditLog.QueryFiltered(audit.Filter{Sources: []string{audit.SourceAuth}, From: &since}, 1, 200)
	return events
}

func requireAuthEvent(t *testing.T, events []audit.Event, action, flow, rotation string, actor uuid.UUID) {
	t.Helper()
	for _, event := range events {
		if event.Action != action || event.ActorID != actor {
			continue
		}
		if event.Detail["flow"] != flow {
			continue
		}
		if rotation != "" && event.Detail["rotation"] != rotation {
			continue
		}
		return
	}
	t.Fatalf("auth event %s flow=%s rotation=%s actor=%s missing from %#v", action, flow, rotation, actor, events)
}

func requireAuthEventIP(t *testing.T, events []audit.Event, action, flow, rotation string, actor uuid.UUID, ip string) {
	t.Helper()
	for _, event := range events {
		if event.Action != action || event.ActorID != actor || event.Detail["flow"] != flow || event.Detail["ip"] != ip {
			continue
		}
		if rotation != "" && event.Detail["rotation"] != rotation {
			continue
		}
		return
	}
	t.Fatalf("auth event %s flow=%s rotation=%s actor=%s ip=%s missing", action, flow, rotation, actor, ip)
}

func TestSQLAuthAuditLogs(t *testing.T) {
	s := sqlAuthAuditServer(t)
	adminID, adminToken := fixUser(t, s, uuid.NewString()+"@auth-audit.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	userEmail := uuid.NewString() + "@auth-audit.test"
	userPassword := "private-password-1234"
	started := time.Now().UTC().Add(-time.Second)
	register := authHTTP(t, s, http.MethodPost, "/auth/register", fmt.Sprintf(`{"email":%q,"password":%q,"displayName":"Audit user"}`, userEmail, userPassword), "", nil, "127.0.0.1:1000", "192.0.2.77, 203.0.113.9")
	if register.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", register.Code, register.Body.String())
	}
	registered := authResponseData(t, register)
	userValue, ok := registered["user"].(map[string]any)
	if !ok {
		t.Fatalf("registered user missing: %#v", registered)
	}
	userID, err := uuid.Parse(userValue["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	registeredAccess := registered["accessToken"].(string)
	if issuedRefreshCookie(t, register).Value == "" {
		t.Fatal("register did not issue a refresh session")
	}

	login := authHTTP(t, s, http.MethodPost, "/auth/login", fmt.Sprintf(`{"email":%q,"password":%q}`, userEmail, userPassword), "", nil, "127.0.0.1:1001", "198.51.100.50, 203.0.113.10")
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	loginData := authResponseData(t, login)
	loginAccess := loginData["accessToken"].(string)
	oldCookie := issuedRefreshCookie(t, login)
	sessionsBeforeRefresh := authSessionCount(t, s, userID)
	refreshOne := authHTTP(t, s, http.MethodPost, "/auth/refresh", "", "", oldCookie, "127.0.0.1:1002", "203.0.113.11")
	if refreshOne.Code != http.StatusOK {
		t.Fatalf("refresh: %d %s", refreshOne.Code, refreshOne.Body.String())
	}
	rotatedCookie := issuedRefreshCookie(t, refreshOne)
	sessionsAfterRefresh := authSessionCount(t, s, userID)
	if sessionsAfterRefresh != sessionsBeforeRefresh+1 {
		t.Fatalf("refresh rotation session count = %d, want %d", sessionsAfterRefresh, sessionsBeforeRefresh+1)
	}
	refreshReplay := authHTTP(t, s, http.MethodPost, "/auth/refresh", "", "", oldCookie, "127.0.0.1:1002", "203.0.113.11")
	if refreshReplay.Code != http.StatusOK || issuedRefreshCookie(t, refreshReplay).Value != rotatedCookie.Value {
		t.Fatalf("grace replay changed replacement: %d %s", refreshReplay.Code, refreshReplay.Body.String())
	}
	if count := authSessionCount(t, s, userID); count != sessionsAfterRefresh {
		t.Fatalf("grace replay created a second replacement session: count=%d want=%d", count, sessionsAfterRefresh)
	}

	wrongPassword := authHTTP(t, s, http.MethodPost, "/auth/login", fmt.Sprintf(`{"email":%q,"password":"wrong-password"}`, userEmail), "", nil, "192.0.2.20:1003", "198.51.100.200")
	unknownUser := authHTTP(t, s, http.MethodPost, "/auth/login", fmt.Sprintf(`{"email":%q,"password":"wrong-password"}`, uuid.NewString()+"@auth-audit.test"), "", nil, "192.0.2.21:1003", "198.51.100.201")
	if wrongPassword.Code != http.StatusUnauthorized || unknownUser.Code != http.StatusUnauthorized {
		t.Fatalf("invalid credentials statuses: known=%d unknown=%d", wrongPassword.Code, unknownUser.Code)
	}

	changeEmail := uuid.NewString() + "@auth-audit.test"
	emailChange := authHTTP(t, s, http.MethodPatch, "/auth/email", fmt.Sprintf(`{"currentPassword":%q,"newEmail":%q}`, userPassword, changeEmail), loginAccess, nil, "192.0.2.22:1004", "198.51.100.202")
	if emailChange.Code != http.StatusOK {
		t.Fatalf("email change: %d %s", emailChange.Code, emailChange.Body.String())
	}
	emailData := authResponseData(t, emailChange)
	emailAccess := emailData["accessToken"].(string)
	newPassword := "private-password-5678"
	passwordChange := authHTTP(t, s, http.MethodPatch, "/auth/password", fmt.Sprintf(`{"currentPassword":%q,"newPassword":%q}`, userPassword, newPassword), emailAccess, nil, "192.0.2.23:1005", "198.51.100.203")
	if passwordChange.Code != http.StatusOK {
		t.Fatalf("password change: %d %s", passwordChange.Code, passwordChange.Body.String())
	}

	events := authEventsSince(t, s, started)
	requireAuthEvent(t, events, "register_success", "register", "", userID)
	requireAuthEvent(t, events, "access_token_issued", "register", "", userID)
	requireAuthEvent(t, events, "login_success", "login", "", userID)
	requireAuthEvent(t, events, "access_token_issued", "login", "", userID)
	requireAuthEvent(t, events, "access_token_issued", "refresh", "rotated", userID)
	requireAuthEvent(t, events, "access_token_issued", "refresh", "grace_replay", userID)
	requireAuthEvent(t, events, "login_failure", "login", "", uuid.Nil)
	requireAuthEvent(t, events, "access_token_issued", "email_change", "", userID)
	requireAuthEvent(t, events, "access_token_issued", "password_change", "", userID)
	requireAuthEventIP(t, events, "register_success", "register", "", userID, "203.0.113.9")
	requireAuthEventIP(t, events, "access_token_issued", "register", "", userID, "203.0.113.9")
	requireAuthEventIP(t, events, "login_success", "login", "", userID, "203.0.113.10")
	requireAuthEventIP(t, events, "access_token_issued", "login", "", userID, "203.0.113.10")
	requireAuthEventIP(t, events, "access_token_issued", "refresh", "rotated", userID, "203.0.113.11")
	requireAuthEventIP(t, events, "access_token_issued", "refresh", "grace_replay", userID, "203.0.113.11")
	requireAuthEventIP(t, events, "login_failure", "login", "", uuid.Nil, "192.0.2.20")
	requireAuthEventIP(t, events, "login_failure", "login", "", uuid.Nil, "192.0.2.21")
	requireAuthEventIP(t, events, "access_token_issued", "email_change", "", userID, "192.0.2.22")
	requireAuthEventIP(t, events, "access_token_issued", "password_change", "", userID, "192.0.2.23")
	for _, event := range events {
		if event.Action == "register_success" && (event.TargetType != "user" || event.TargetID != userID.String() || event.Summary != "用户注册成功") {
			t.Fatalf("registration event row fields mismatch: %#v", event)
		}
		if event.Action == "login_failure" && event.ActorID != uuid.Nil {
			t.Fatalf("failed login identified an actor: %#v", event)
		}
		for key := range event.Detail {
			if key != "ip" && key != "flow" && key != "rotation" {
				t.Fatalf("unexpected auth detail key %q in %#v", key, event.Detail)
			}
		}
	}
	var authJSON strings.Builder
	encodedEvents, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	authJSON.Write(encodedEvents)
	for _, secret := range []string{userEmail, changeEmail, userPassword, newPassword, registeredAccess, loginAccess, oldCookie.Value, rotatedCookie.Value} {
		if strings.Contains(authJSON.String(), secret) {
			t.Fatalf("auth audit detail leaked request secret %q", secret)
		}
	}
	if eventsForUser := events; len(eventsForUser) == 0 {
		t.Fatal("auth events missing")
	}

	var authLog struct {
		Data struct {
			Items            []audit.Event        `json:"items"`
			AvailableSources []string             `json:"availableSources"`
			AvailableActions []audit.ActionOption `json:"availableActions"`
		} `json:"data"`
	}
	logResponse := doJSON(t, s, http.MethodGet, "/admin/logs?sources=auth", adminToken, "")
	if logResponse.Code != http.StatusOK {
		t.Fatalf("admin logs: %d %s", logResponse.Code, logResponse.Body.String())
	}
	if err := json.Unmarshal(logResponse.Body.Bytes(), &authLog); err != nil {
		t.Fatal(err)
	}
	if !containsString(authLog.Data.AvailableSources, "auth") || !containsAction(authLog.Data.AvailableActions, "auth", "register_success") || !containsAction(authLog.Data.AvailableActions, "auth", "login_success") || !containsAction(authLog.Data.AvailableActions, "user", "email_change") || !containsAction(authLog.Data.AvailableActions, "user", "password_change") || len(authLog.Data.Items) == 0 {
		t.Fatalf("auth log catalog/filter missing: %#v", authLog.Data)
	}
	plainID, plainToken := fixUser(t, s, uuid.NewString()+"@auth-audit.test")
	if plainID == adminID {
		t.Fatal("fixture users should be distinct")
	}
	denied := doJSON(t, s, http.MethodGet, "/admin/logs", plainToken, "")
	if denied.Code != http.StatusForbidden {
		t.Fatalf("non-admin read logs: %d %s", denied.Code, denied.Body.String())
	}
}

func TestSQLAuthAuditFailuresRollbackIssuance(t *testing.T) {
	s := sqlAuthAuditServer(t)
	ownerID, ownerAccess := fixUser(t, s, uuid.NewString()+"@auth-audit-failure.test")
	owner, ok := s.auth.UserByID(ownerID)
	if !ok {
		t.Fatal("fixture user missing")
	}
	dropFailure := installAuthAuditFailure(t, s.stateStore.DB)
	t.Cleanup(dropFailure)

	newEmail := uuid.NewString() + "@auth-audit-failure.test"
	register := authHTTP(t, s, http.MethodPost, "/auth/register", fmt.Sprintf(`{"email":%q,"password":"password1234","displayName":"Rollback"}`, newEmail), "", nil, "127.0.0.1:2001", "203.0.113.20")
	if register.Code != http.StatusServiceUnavailable || hasRefreshCookie(register) || authUserExists(t, s, newEmail) {
		t.Fatalf("registration audit failure did not roll back account/session: %d %s cookies=%#v exists=%v", register.Code, register.Body.String(), register.Result().Cookies(), authUserExists(t, s, newEmail))
	}

	loginFailure := authHTTP(t, s, http.MethodPost, "/auth/login", fmt.Sprintf(`{"email":%q,"password":"bad-password"}`, owner.Email), "", nil, "127.0.0.1:2002", "203.0.113.21")
	if loginFailure.Code != http.StatusServiceUnavailable || hasRefreshCookie(loginFailure) {
		t.Fatalf("login audit failure status/cookie: %d %s", loginFailure.Code, loginFailure.Body.String())
	}
	sessionsBeforeLogin := authSessionCount(t, s, ownerID)
	loginSuccessFailure := authHTTP(t, s, http.MethodPost, "/auth/login", fmt.Sprintf(`{"email":%q,"password":"password1234"}`, owner.Email), "", nil, "127.0.0.1:2002", "203.0.113.21")
	if loginSuccessFailure.Code != http.StatusServiceUnavailable || hasRefreshCookie(loginSuccessFailure) || authSessionCount(t, s, ownerID) != sessionsBeforeLogin || authEventCount(t, s, ownerID) != 0 {
		t.Fatalf("successful login audit failure returned a token or committed a partial login: %d %s", loginSuccessFailure.Code, loginSuccessFailure.Body.String())
	}

	beforeEmail := owner.Email
	beforeEmailSessions := authSessionCount(t, s, ownerID)
	failedEmail := uuid.NewString() + "@auth-audit-failure.test"
	emailChangeFailure := authHTTP(t, s, http.MethodPatch, "/auth/email", fmt.Sprintf(`{"currentPassword":"password1234","newEmail":%q}`, failedEmail), ownerAccess, nil, "127.0.0.1:2003", "203.0.113.22")
	var afterEmail string
	if err := s.stateStore.DB.QueryRow(`SELECT email FROM auth.users WHERE id=$1`, ownerID).Scan(&afterEmail); err != nil {
		t.Fatal(err)
	}
	if emailChangeFailure.Code != http.StatusServiceUnavailable || hasRefreshCookie(emailChangeFailure) || beforeEmail != afterEmail || beforeEmailSessions != authSessionCount(t, s, ownerID) {
		t.Fatalf("email audit failure did not roll back account/session: %d %s", emailChangeFailure.Code, emailChangeFailure.Body.String())
	}

	var beforeHash string
	if err := s.stateStore.DB.QueryRow(`SELECT password_hash FROM auth.users WHERE id=$1`, ownerID).Scan(&beforeHash); err != nil {
		t.Fatal(err)
	}
	beforeSessions := authSessionCount(t, s, ownerID)
	passwordChange := authHTTP(t, s, http.MethodPatch, "/auth/password", `{"currentPassword":"password1234","newPassword":"replacement-password-1234"}`, ownerAccess, nil, "127.0.0.1:2003", "203.0.113.22")
	var afterHash string
	if err := s.stateStore.DB.QueryRow(`SELECT password_hash FROM auth.users WHERE id=$1`, ownerID).Scan(&afterHash); err != nil {
		t.Fatal(err)
	}
	if passwordChange.Code != http.StatusServiceUnavailable || hasRefreshCookie(passwordChange) || beforeHash != afterHash || beforeSessions != authSessionCount(t, s, ownerID) {
		t.Fatalf("password audit failure did not roll back mutation/session: %d %s", passwordChange.Code, passwordChange.Body.String())
	}

	oldRefresh := s.auth.NewRefreshToken(owner)
	oldCookie := &http.Cookie{Name: "refresh_token", Value: oldRefresh}
	sessionsBeforeRotation := authSessionCount(t, s, ownerID)
	refreshFailure := authHTTP(t, s, http.MethodPost, "/auth/refresh", "", "", oldCookie, "127.0.0.1:2004", "203.0.113.23")
	var revoked sql.NullTime
	if err := s.stateStore.DB.QueryRow(`SELECT revoked_at FROM auth.sessions WHERE token_hash=$1`, authTokenHash(oldRefresh)).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if refreshFailure.Code != http.StatusServiceUnavailable || hasRefreshCookie(refreshFailure) || revoked.Valid || sessionsBeforeRotation != authSessionCount(t, s, ownerID) {
		t.Fatalf("rotation audit failure did not roll back session chain: %d %s revoked=%v", refreshFailure.Code, refreshFailure.Body.String(), revoked.Valid)
	}

	dropFailure()
	retry := authHTTP(t, s, http.MethodPost, "/auth/refresh", "", "", oldCookie, "127.0.0.1:2005", "203.0.113.24")
	if retry.Code != http.StatusOK || authSessionCount(t, s, ownerID) != sessionsBeforeRotation+1 {
		t.Fatalf("old refresh token was not usable after rollback: %d %s", retry.Code, retry.Body.String())
	}
}

func hasRefreshCookie(response *httptest.ResponseRecorder) bool {
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "refresh_token" && cookie.MaxAge > 0 {
			return true
		}
	}
	return false
}

func authTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func containsAction(items []audit.ActionOption, source, action string) bool {
	for _, item := range items {
		if item.Source == source && item.Action == action {
			return true
		}
	}
	return false
}

func authSessionCount(t *testing.T, s *Server, id uuid.UUID) int {
	t.Helper()
	var count int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM auth.sessions WHERE user_id=$1`, id).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func authEventCount(t *testing.T, s *Server, id uuid.UUID) int {
	t.Helper()
	var count int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM audit.events WHERE source='auth' AND actor_id=$1`, id).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func authUserExists(t *testing.T, s *Server, email string) bool {
	t.Helper()
	var exists bool
	if err := s.stateStore.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM auth.users WHERE email=$1)`, email).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func installAuthAuditFailure(t *testing.T, db *sql.DB) func() {
	t.Helper()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	function := "public.fail_auth_audit_" + suffix
	trigger := "fail_auth_audit_" + suffix
	if _, err := db.Exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.source='auth' THEN RAISE EXCEPTION 'test auth audit failure'; END IF; RETURN NEW; END $$`, function)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON audit.events FOR EACH ROW EXECUTE FUNCTION %s()`, trigger, function)); err != nil {
		_, _ = db.Exec(fmt.Sprintf(`DROP FUNCTION %s()`, function))
		t.Fatal(err)
	}
	return func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON audit.events`, trigger))
		_, _ = db.Exec(fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, function))
	}
}
