package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"hsoj/internal/audit"
	"hsoj/internal/recaptcha"
)

func TestPolicyDisablesOnlySelectedOperation(t *testing.T) {
	s := fixServer(t)
	flags := recaptcha.Defaults()
	flags["problem_list"] = false
	_, err := s.recaptcha.Update(context.Background(), uuid.New(), flags, 0, "list exemption", nil)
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
	w := doJSON(t, s, "GET", "/security/recaptcha-policy", "", "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "list exemption") || strings.Contains(w.Body.String(), "changedBy") {
		t.Fatal("bootstrap leaked admin history")
	}
}
func TestRecaptchaSettingsPermissionsAndRestore(t *testing.T) {
	s := fixServer(t)
	admin, token := fixUser(t, s, "policy-admin@example.com")
	s.auth.SetRole(admin, "admin")
	_, member := fixUser(t, s, "policy-member@example.com")
	flags := recaptcha.Defaults()
	flags["login"] = false
	body := mustJSON(map[string]any{"enabled": flags, "baseRevisionNo": 0, "reason": "optional login"})
	for _, path := range []string{"/admin/recaptcha", "/admin/recaptcha/revisions"} {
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
	invalidFlags["login"] = nil
	if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, mustJSON(map[string]any{"enabled": invalidFlags, "baseRevisionNo": 0, "reason": "invalid null"})); w.Code != 400 {
		t.Fatalf("null selection accepted: %d", w.Code)
	}
	for name, selections := range map[string]map[string]bool{
		"partial catalog": {"login": false},
		"unknown operation": func() map[string]bool {
			copy := make(map[string]bool, len(flags))
			for key, value := range flags {
				copy[key] = value
			}
			delete(copy, "login")
			copy["retired_operation"] = false
			return copy
		}(),
	} {
		if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, mustJSON(map[string]any{"enabled": selections, "baseRevisionNo": 0, "reason": "invalid selection"})); w.Code != 400 {
			t.Fatalf("%s accepted: %d %s", name, w.Code, w.Body.String())
		}
	}
	if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, mustJSON(map[string]any{"enabled": flags, "baseRevisionNo": 0, "reason": strings.Repeat("x", 2049)})); w.Code != 400 {
		t.Fatalf("overlong reason accepted: %d", w.Code)
	}
	if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, body); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if w := doJSON(t, s, "PUT", "/admin/recaptcha", token, body); w.Code != 409 {
		t.Fatalf("stale write: %d", w.Code)
	}
	h, _ := s.recaptcha.History(context.Background())
	w := doJSON(t, s, "POST", "/admin/recaptcha/revisions/"+h[1].ID.String()+"/restore", token, mustJSON(map[string]any{"baseRevisionNo": h[0].RevisionNo, "reason": "restore initial"}))
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	current, _ := s.recaptcha.Current(context.Background())
	if !current.Enabled["login"] {
		t.Fatal("initial policy not restored")
	}
}
func TestAdminLogFiltersAndCatalog(t *testing.T) {
	s := fixServer(t)
	actor, token := fixUser(t, s, "log-filter-admin@example.com")
	s.auth.SetRole(actor, "admin")
	other := uuid.New()
	s.auditLog.Record("problem", "SameCode", actor, "", "", "first", "", nil)
	s.auditLog.Record("team", "SameCode", other, "", "", "wrong source", "", nil)
	s.auditLog.Record("problem", "OtherCode", actor, "", "", "other action", "", nil)
	q := url.Values{"actions": {"problem:SameCode"}, "actorIds": {actor.String()}, "from": {time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}, "to": {time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "pageSize": {"1"}}
	w := doJSON(t, s, "GET", "/admin/logs?"+q.Encode(), token, "")
	var got struct {
		Data struct {
			Items            []audit.Event
			Total            int
			AvailableActions []audit.ActionOption
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || got.Data.Total != 1 || len(got.Data.Items) != 1 || got.Data.Items[0].Summary != "first" || len(got.Data.AvailableActions) != 3 {
		t.Fatalf("filtered logs: %s %v", w.Body.String(), err)
	}
	for _, query := range []string{"from=bad", "actorIds=bad", "sources=unknown", "actions=unqualified", "from=2026-02-03T00:00:00Z&to=2026-02-01T00:00:00Z"} {
		w := doJSON(t, s, "GET", "/admin/logs?"+query, token, "")
		if w.Code != 400 {
			t.Fatalf("invalid query %s => %d", query, w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/admin/logs?actions=problem:SameCode&sources=team", nil)
	filter, err := parseLogFilter(r)
	if err != nil || !filter.Matches("team", "OtherCode", other.String(), time.Now()) || filter.Matches("problem", "OtherCode", other.String(), time.Now()) {
		t.Fatal("source and child selection must be a union")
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
