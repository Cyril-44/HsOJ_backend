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
	record := doJSON(t, s, http.MethodGet, "/personal/drive", token, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"ownerId":"`+userID.String()+`"`) {
		t.Fatalf("drive provision: %d %s", record.Code, record.Body.String())
	}

	// A file batch creates one whole-drive operation.
	record = doJSON(t, s, http.MethodPost, "/personal/drive/entries", token,
		`{"expectedRevision":0,"files":[{"name":"notes.md","contentType":"text/markdown","content":"# v1"}]}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", record.Code, record.Body.String())
	}
	var uploaded struct {
		Data struct {
			Revision int64 `json:"revision"`
			Items    []struct {
				ID     string `json:"id"`
				FileID string `json:"fileId"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &uploaded); err != nil || uploaded.Data.Revision != 1 || len(uploaded.Data.Items) != 1 {
		t.Fatalf("upload result: %s (%v)", record.Body.String(), err)
	}
	entryID, fileID := uploaded.Data.Items[0].ID, uploaded.Data.Items[0].FileID
	record = doJSON(t, s, http.MethodGet, "/personal/files/"+fileID+"/download-url", token, "")
	if record.Code != http.StatusOK || strings.Contains(record.Body.String(), "preview") {
		t.Fatalf("download pointer: %d %s", record.Code, record.Body.String())
	}

	// Delete is a new snapshot with no recycle-bin state. Restore one selected
	// file from the deletion's before snapshot, preserving its immutable bytes.
	record = doJSON(t, s, http.MethodPost, "/personal/drive/operations", token,
		`{"expectedRevision":1,"action":"delete","entryIds":["`+entryID+`"],"reason":"remove file"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", record.Code, record.Body.String())
	}
	var deleted struct {
		Data struct {
			Revision int64 `json:"revision"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &deleted); err != nil || deleted.Data.Revision != 2 {
		t.Fatalf("delete response: %s (%v)", record.Body.String(), err)
	}
	record = doJSON(t, s, http.MethodGet, "/personal/drive/entries", token, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"total":0`) {
		t.Fatalf("deleted file should not be listed: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/personal/drive/history?pageSize=10", token, "")
	var history struct {
		Data struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			Total int `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &history); err != nil || record.Code != http.StatusOK || history.Data.Total != 2 || len(history.Data.Items) != 2 {
		t.Fatalf("history: %d %s (%v)", record.Code, record.Body.String(), err)
	}
	deleteOperation := history.Data.Items[0].ID
	record = doJSON(t, s, http.MethodPost, "/personal/drive/history/"+deleteOperation+"/restore", token,
		`{"expectedRevision":2,"source":"before","entryIds":["`+entryID+`"],"reason":"restore selected file"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"revision":3`) {
		t.Fatalf("selected history restore: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/personal/files/"+fileID+"/raw", token, "")
	if record.Code != http.StatusOK || record.Body.String() != "# v1" {
		t.Fatalf("restored bytes: %d %s", record.Code, record.Body.String())
	}

	// Other users' drives are isolated.
	record = doJSON(t, s, http.MethodGet, "/personal/drive/entries", otherToken, "")
	if record.Code != http.StatusOK || strings.Contains(record.Body.String(), "notes.md") {
		t.Fatalf("drive isolation: %d %s", record.Code, record.Body.String())
	}
}
