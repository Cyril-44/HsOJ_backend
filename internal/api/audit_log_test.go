package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Site-wide audit log: security changes, permission batches and admin
// operations all land as filterable, paginated events.

func TestAuditLogRecordsAndPages(t *testing.T) {
	s := fixServer(t)
	_, userToken := fixUser(t, s, "audit-user@hsoj.local")
	adminID, adminToken := fixUser(t, s, "audit-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	// Security change: password.
	request := httptest.NewRequest(http.MethodPatch, "/auth/password", strings.NewReader(
		`{"currentPassword":"password1234","newPassword":"new-password-12345"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+userToken)
	record := httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("change password: %d %s", record.Code, record.Body.String())
	}

	// Admin operation: role change (needs the captcha stub to pass — fixServer
	// leaves recaptcha disabled, so plain requests go through).
	request = httptest.NewRequest(http.MethodPatch, "/admin/users/"+userToken[:0], nil)
	_ = request // target resolved below via the directory

	// Resolve the plain user's id through the directory.
	request = httptest.NewRequest(http.MethodGet, "/admin/users?q=audit-user", nil)
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	var dir struct {
		Data struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &dir); err != nil || len(dir.Data.Items) != 1 {
		t.Fatalf("directory lookup: %v %s", err, record.Body.String())
	}
	target := dir.Data.Items[0].ID

	request = httptest.NewRequest(http.MethodPatch, "/admin/users/"+target, strings.NewReader(
		`{"role":"moderator","reason":"audit test"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+adminToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("role change: %d %s", record.Code, record.Body.String())
	}

	// The log viewer: page through everything, then filter by source.
	logs := func(query string) (sources []string, total int) {
		request := httptest.NewRequest(http.MethodGet, "/admin/logs"+query, nil)
		request.Header.Set("Authorization", "Bearer "+adminToken)
		record := httptest.NewRecorder()

		s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusOK {
			t.Fatalf("logs %s: %d %s", query, record.Code, record.Body.String())
		}
		var response struct {
			Data struct {
				Items []struct {
					Source  string `json:"source"`
					Action  string `json:"action"`
					Summary string `json:"summary"`
				} `json:"items"`
				Total int `json:"total"`
			} `json:"data"`
		}
		if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		for _, item := range response.Data.Items {
			sources = append(sources, item.Source+":"+item.Action)
		}
		return sources, response.Data.Total
	}

	all, total := logs("")
	if total < 2 {
		t.Fatalf("expected both events, got %d: %v", total, all)
	}
	found := map[string]bool{}
	for _, entry := range all {
		found[entry] = true
	}
	if !found["user:password_change"] {
		t.Fatalf("password_change missing: %v", all)
	}
	if !found["admin:role_change"] {
		t.Fatalf("role_change missing: %v", all)
	}

	// Source filter narrows to exactly the user events.
	userOnly, total := logs("?sources=user")
	if total != 1 || userOnly[0] != "user:password_change" {
		t.Fatalf("source filter: %v total=%d", userOnly, total)
	}

	// Non-admin cannot read the log.
	request = httptest.NewRequest(http.MethodGet, "/admin/logs", nil)
	request.Header.Set("Authorization", "Bearer "+userToken)
	record = httptest.NewRecorder()

	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusForbidden {
		t.Fatalf("non-admin logs access: %d", record.Code)
	}
}
