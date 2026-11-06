package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"hsoj/internal/audit"
	"hsoj/internal/platform/iplocation"
)

func TestAdminLogGroupsAndDerivedIPLocationBoundary(t *testing.T) {
	s := fixServer(t)
	adminID, adminToken := fixUser(t, s, "audit-groups-admin@example.com")
	userID, userToken := fixUser(t, s, "audit-groups-user@example.com")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	s.auditLog.Record(audit.SourceAuth, "login_success", userID, "", "", "auth", "", map[string]any{"ip": "127.0.0.1"})
	s.auditLog.Record(audit.SourceUser, "account_update", userID, "", "", "account", "", nil)
	s.auditLog.Record(audit.SourceUser, "drive_upload", adminID, "", "", "drive upload", "", nil)
	s.auditLog.Record(audit.SourceUser, "drivexfoo", userID, "", "", "nonliteral", "", nil)
	s.auditLog.Record(audit.SourceProblem, "file_upload", userID, "", "", "problem file", "", nil)

	response := struct {
		Data struct {
			Items []struct {
				Summary    string               `json:"summary"`
				Detail     map[string]any       `json:"detail"`
				IPLocation *iplocation.Location `json:"ipLocation"`
			} `json:"items"`
			Total           int      `json:"total"`
			AvailableGroups []string `json:"availableGroups"`
		} `json:"data"`
	}{}
	w := doJSON(t, s, http.MethodGet, "/admin/logs?groups=drive_operations", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("drive group: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.Total != 1 || response.Data.Items[0].Summary != "drive upload" {
		t.Fatalf("drive group result total=%d items=%+v", response.Data.Total, response.Data.Items)
	}
	if len(response.Data.AvailableGroups) != 2 || response.Data.AvailableGroups[0] != audit.GroupAccountSecurity ||
		response.Data.AvailableGroups[1] != audit.GroupDriveOperations {
		t.Fatalf("available groups = %v", response.Data.AvailableGroups)
	}

	query := url.Values{
		"sources": {"problem"}, "actions": {"auth:login_success"}, "groups": {"drive_operations"},
	}
	w = doJSON(t, s, http.MethodGet, "/admin/logs?"+query.Encode(), adminToken, "")
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || response.Data.Total != 3 {
		t.Fatalf("union result: %d %s %v", w.Code, w.Body.String(), err)
	}

	w = doJSON(t, s, http.MethodGet, "/admin/logs?groups=account_security,drive_operations", adminToken, "")
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || response.Data.Total != 4 {
		t.Fatalf("combined groups: %d %s %v", w.Code, w.Body.String(), err)
	}
	foundLocation := false
	for _, item := range response.Data.Items {
		if item.Summary == "auth" {
			foundLocation = true
			if item.IPLocation == nil || item.IPLocation.Kind != "private" {
				t.Fatalf("private IP location = %+v", item.IPLocation)
			}
			if len(item.Detail) != 1 || item.Detail["ip"] != "127.0.0.1" {
				t.Fatalf("derived location leaked into persisted detail: %+v", item.Detail)
			}
		}
	}
	if !foundLocation {
		t.Fatalf("auth event missing from combined groups: %+v", response.Data.Items)
	}

	repeated := url.Values{"groups": []string{" drive_operations ", "account_security", "drive_operations"}}
	w = doJSON(t, s, http.MethodGet, "/admin/logs?"+repeated.Encode(), adminToken, "")
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || response.Data.Total != 4 {
		t.Fatalf("repeated normalized groups: %d %s %v", w.Code, w.Body.String(), err)
	}

	for _, query := range []string{"groups=invalid", "groups=account_security,invalid", "groups=drive_operations&groups=invalid"} {
		if w := doJSON(t, s, http.MethodGet, "/admin/logs?"+query, adminToken, ""); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid groups %s => %d %s", query, w.Code, w.Body.String())
		}
	}
	if w := doJSON(t, s, http.MethodGet, "/admin/logs?groups=drive_operations", userToken, ""); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin logs access => %d", w.Code)
	}

	for _, query := range []string{"groups=account_security", "groups=,,"} {
		w := doJSON(t, s, http.MethodGet, "/admin/operations?"+query, adminToken, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("operation groups %s => %d %s", query, w.Code, w.Body.String())
		}
	}
	w = doJSON(t, s, http.MethodGet, "/admin/operations?groups=&groups=account_security", adminToken, "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("repeated operation groups => %d %s", w.Code, w.Body.String())
	}
}
