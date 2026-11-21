package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	contract "hsoj/api"

	"hsoj/internal/recaptcha"
)

func TestPolicyDisablesOnlySelectedOperation(t *testing.T) {
	s := fixServer(t)
	flags := recaptcha.Defaults()
	operation, ok := contract.Match(http.MethodGet, "/problems")
	if !ok {
		t.Fatal("problem list missing from operation catalog")
	}
	flags[operation.OperationID] = false
	current, _ := s.recaptcha.Current(context.Background())
	_, err := s.recaptcha.Update(context.Background(), uuid.New(), flags, current.RevisionNo, "list exemption")
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.RecaptchaEnabled = true // No secret: enabled operations must fail closed.
	_, token := fixUser(t, s, "policy@example.com")
	if w := doJSON(t, s, "GET", "/problems", token, ""); w.Code != 200 {
		t.Fatalf("disabled list: %d %s", w.Code, w.Body.String())
	}
	if w := doJSON(t, s, "POST", "/submissions", token, `{}`); w.Code != 503 {
		t.Fatalf("enabled submit: %d", w.Code)
	}
	if w := doJSON(t, s, "GET", "/problems", "", ""); w.Code != 401 {
		t.Fatalf("disabled captcha bypassed auth: %d", w.Code)
	}
	w := doJSON(t, s, "GET", "/auth/recaptcha-policy", "", "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "list exemption") || strings.Contains(w.Body.String(), "changedBy") || strings.Contains(w.Body.String(), "reason") {
		t.Fatal("bootstrap leaked admin history")
	}
}
func TestRecaptchaSettingsPermissionsAndCurrentValue(t *testing.T) {
	s := fixServer(t)
	admin, token := fixUser(t, s, "policy-admin@example.com")
	s.auth.SetRole(admin, "admin")
	_, member := fixUser(t, s, "policy-member@example.com")
	flags := recaptcha.Defaults()
	login, ok := contract.Match(http.MethodPost, "/auth/login")
	if !ok {
		t.Fatal("login missing from operation catalog")
	}
	flags[login.OperationID] = false
	current, _ := s.recaptcha.Current(context.Background())
	base := current.RevisionNo
	body := mustJSON(map[string]any{"enabled": flags, "baseRevisionNo": base, "reason": "optional login"})
	for _, path := range []string{"/admin/recaptcha"} {
		if w := doJSON(t, s, "GET", path, member, ""); w.Code != 403 {
			t.Fatalf("member read: %d", w.Code)
		}
	}
	if w := doJSON(t, s, "PUT", "/admin/recaptcha", member, body); w.Code != 403 {
		t.Fatalf("member write: %d", w.Code)
	}
	invalidFlags := map[string]any{}
	for key, value := range flags {
		invalidFlags[key] = value
	}
	invalidFlags[login.OperationID] = nil
	if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, mustJSON(map[string]any{"enabled": invalidFlags, "baseRevisionNo": base, "reason": "invalid null"})); w.Code != 400 {
		t.Fatalf("null selection accepted: %d", w.Code)
	}
	for name, selections := range map[string]map[string]bool{
		"partial catalog": {login.OperationID: false},
		"unknown operation": func() map[string]bool {
			copy := make(map[string]bool, len(flags))
			for key, value := range flags {
				copy[key] = value
			}
			delete(copy, login.OperationID)
			copy["retired_operation"] = false
			return copy
		}(),
	} {
		if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, mustJSON(map[string]any{"enabled": selections, "baseRevisionNo": base, "reason": "invalid selection"})); w.Code != 400 {
			t.Fatalf("%s accepted: %d %s", name, w.Code, w.Body.String())
		}
	}
	if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, mustJSON(map[string]any{"enabled": flags, "baseRevisionNo": base, "reason": strings.Repeat("x", 2049)})); w.Code != 400 {
		t.Fatalf("overlong reason accepted: %d", w.Code)
	}
	if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, body); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, body); w.Code != 409 {
		t.Fatalf("stale write: %d", w.Code)
	}
	updated, _ := s.recaptcha.Current(context.Background())
	if updated.RevisionNo != base+1 || updated.Enabled[login.OperationID] {
		t.Fatalf("current policy not updated: %+v", updated)
	}
}
func TestAdminLogFiltersAndCatalog(t *testing.T) {
	operation, ok := contract.Match(http.MethodPost, "/auth/register")
	if !ok {
		t.Fatal("register missing from operation catalog")
	}
	actor := uuid.New()
	query := url.Values{"operationIds": {operation.OperationID}, "actorIds": {actor.String()}, "from": {time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}, "to": {time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}}
	filter, err := parseRequestLogFilter(httptest.NewRequest(http.MethodGet, "/admin/logs?"+query.Encode(), nil))
	if err != nil || len(filter.OperationIDs) != 1 || filter.OperationIDs[0] != operation.OperationID || len(filter.ActorIDs) != 1 || filter.ActorIDs[0] != actor.String() || filter.From == nil || filter.To == nil {
		t.Fatalf("parsed request log filter = %#v, err=%v", filter, err)
	}
	for _, raw := range []string{"operationIds=unknown", "from=bad", "actorIds=bad", "from=2026-02-03T00:00:00Z&to=2026-02-01T00:00:00Z"} {
		if _, err := parseRequestLogFilter(httptest.NewRequest(http.MethodGet, "/admin/logs?"+raw, nil)); err == nil {
			t.Fatalf("invalid filter accepted: %s", raw)
		}
	}
}
func TestLLMSettingsRequireExplicitModelForEveryProvider(t *testing.T) {
	s := fixServer(t)
	actor, token := fixUser(t, s, "model-admin@example.com")
	s.auth.SetRole(actor, "admin")
	for _, body := range []string{`{"provider":"codex","model":" "}`, `{"provider":"openai-compatible","baseUrl":"https://example.invalid","apiKey":"fixture","model":""}`, `{"provider":" ","model":"m","baseUrl":"https://example.invalid","apiKey":"fixture"}`} {
		if w := doJSON(t, s, "PUT", "/admin/llm", token, body); w.Code != 400 {
			t.Fatalf("empty model/provider accepted: %s", w.Body.String())
		}
	}
	if w := doJSON(t, s, "PUT", "/admin/llm", token, `{"provider":" codex ","model":"gpt-6-luna"}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}
