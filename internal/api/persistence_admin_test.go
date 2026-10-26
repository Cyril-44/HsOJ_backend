package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

// Persistence + drive + admin acceptance suite.

func TestFirstUserBecomesAdmin(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	first, firstToken, err := s.auth.Register("founder@hsoj.local", "password1234", "Founder")
	if err != nil {
		t.Fatal(err)
	}
	if first.Role != "admin" || !first.IsActive {
		t.Fatalf("first user must bootstrap as active admin: %+v", first)
	}
	second, _, _ := s.auth.Register("second@hsoj.local", "password1234", "Second")
	if second.Role != "user" {
		t.Fatalf("second user must stay plain: %+v", second.Role)
	}
	// The founder can use admin surfaces immediately.
	request := doJSON(t, s, http.MethodGet, "/admin/users", firstToken, "")
	if request.Code != http.StatusOK || !strings.Contains(request.Body.String(), "founder@hsoj.local") {
		t.Fatalf("founder admin listing: %d %s", request.Code, request.Body.String())
	}
	// The second user cannot.
	_, secondToken, _ := s.auth.Login("second@hsoj.local", "password1234")
	request = doJSON(t, s, http.MethodGet, "/admin/users", secondToken, "")
	if request.Code != http.StatusForbidden {
		t.Fatalf("non-admin listing must 403: %d", request.Code)
	}
}

func TestAdminUserManagement(t *testing.T) {
	s := fixServer(t)
	adminID, adminToken := fixUser(t, s, "am-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	targetID, _ := fixUser(t, s, "am-target@hsoj.local")
	_, plainToken := fixUser(t, s, "am-plain@hsoj.local")

	// Directory listing with filters.
	record := doJSON(t, s, http.MethodGet, "/admin/users?q=am-target", adminToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "am-target@hsoj.local") {
		t.Fatalf("admin list: %d %s", record.Code, record.Body.String())
	}
	// Non-admins are rejected.
	record = doJSON(t, s, http.MethodGet, "/admin/users", plainToken, "")
	if record.Code != http.StatusForbidden {
		t.Fatalf("plain list: %d", record.Code)
	}
	// Promote to moderator with a reason; exactly one field per call.
	record = doJSON(t, s, http.MethodPatch, "/admin/users/"+targetID.String(), adminToken,
		`{"role":"moderator","reason":"帮扶"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"role":"moderator"`) {
		t.Fatalf("role patch: %d %s", record.Code, record.Body.String())
	}
	// Suspend revokes access immediately; re-activate restores it.
	record = doJSON(t, s, http.MethodPatch, "/admin/users/"+targetID.String(), adminToken,
		`{"isActive":false,"reason":"违规"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"isActive":false`) {
		t.Fatalf("suspend: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodPatch, "/admin/users/"+targetID.String(), adminToken,
		`{"isActive":true,"reason":"解封"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("activate: %d %s", record.Code, record.Body.String())
	}
	// Self-modification and multi-field bodies are rejected.
	record = doJSON(t, s, http.MethodPatch, "/admin/users/"+adminID.String(), adminToken, `{"role":"user","reason":"x"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("self patch: %d", record.Code)
	}
	record = doJSON(t, s, http.MethodPatch, "/admin/users/"+targetID.String(), adminToken, `{"role":"user","isActive":true,"reason":"x"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("multi-field patch: %d", record.Code)
	}
}

func TestCloudDriveLifecycle(t *testing.T) {
	s := fixServer(t)
	userID, token := fixUser(t, s, "drive-user@hsoj.local")
	_, otherToken := fixUser(t, s, "drive-other@hsoj.local")

	// Drive provisions lazily and is stable.
	record := doJSON(t, s, http.MethodGet, "/drives/me", token, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"ownerId":"`+userID.String()+`"`) {
		t.Fatalf("drive provision: %d %s", record.Code, record.Body.String())
	}

	// Upload v1, then a new version of the same node.
	record = doJSON(t, s, http.MethodPost, "/drives/me/nodes", token,
		`{"name":"notes.md","contentType":"text/markdown","content":"# v1"}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", record.Code, record.Body.String())
	}
	var node struct {
		Data struct {
			ID      string `json:"id"`
			FileID  string `json:"fileId"`
			Version int    `json:"version"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.String()), &node); err != nil {
		t.Fatal(err)
	}
	if node.Data.Version != 1 {
		t.Fatalf("first version: %+v", node.Data)
	}
	record = doJSON(t, s, http.MethodPost, "/drives/me/nodes", token,
		`{"nodeId":"`+node.Data.ID+`","contentType":"text/markdown","content":"# v2"}`)
	if record.Code != http.StatusCreated || !strings.Contains(record.Body.String(), `"version":2`) {
		t.Fatalf("new version: %d %s", record.Code, record.Body.String())
	}

	// Version history and restore-as-new-version.
	record = doJSON(t, s, http.MethodGet, "/drives/me/nodes/"+node.Data.ID+"/versions", token, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"versionNo":2`) {
		t.Fatalf("versions: %d %s", record.Code, record.Body.String())
	}
	var restored struct {
		Data struct {
			FileID  string `json:"fileId"`
			Version int    `json:"version"`
		} `json:"data"`
	}
	record = doJSON(t, s, http.MethodPost, "/drives/me/nodes/"+node.Data.ID+"/versions/1/restore", token,
		`{"reason":"回滚内容"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"version":3`) {
		t.Fatalf("restore: %d %s", record.Code, record.Body.String())
	}
	if err := json.Unmarshal([]byte(record.Body.Bytes()), &restored); err != nil || restored.Data.FileID == "" {
		t.Fatalf("restore response: %s (%v)", record.Body.String(), err)
	}
	// The download pointer contains no bytes or bearer capability.
	record = doJSON(t, s, http.MethodGet, "/drives/me/files/"+restored.Data.FileID+"/download-url", token, "")
	if record.Code != http.StatusOK || strings.Contains(record.Body.String(), "preview") {
		t.Fatalf("download pointer: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/files/"+restored.Data.FileID+"/raw", token, "")
	if record.Code != http.StatusOK || record.Body.String() != "# v1" {
		t.Fatalf("restored bytes: %d %s", record.Code, record.Body.String())
	}

	// Soft delete keeps history; the node disappears from the active list.
	record = doJSON(t, s, http.MethodDelete, "/drives/me/nodes/"+node.Data.ID, token, `{"reason":"清理"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/drives/me/nodes?showDeleted=true", token, "")
	var listing struct {
		Data struct {
			Items []struct {
				ID        string  `json:"id"`
				DeletedAt *string `json:"deletedAt"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.Bytes()), &listing); err != nil {
		t.Fatal(err)
	}
	found, deleted := false, false
	for _, item := range listing.Data.Items {
		if item.ID == node.Data.ID {
			found = true
			deleted = item.DeletedAt != nil
		}
	}
	if !found || !deleted {
		t.Fatalf("soft delete must keep history: found=%v deleted=%v", found, deleted)
	}

	// Other users' drives are isolated.
	record = doJSON(t, s, http.MethodGet, "/drives/me/nodes", otherToken, "")
	if record.Code != http.StatusOK || strings.Contains(record.Body.String(), "notes.md") {
		t.Fatalf("drive isolation: %d %s", record.Code, record.Body.String())
	}
}
