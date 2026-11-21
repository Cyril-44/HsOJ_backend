package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/storage"
)

func createDriveFileForTest(t *testing.T, s *Server, owner uuid.UUID, filePath, content string) storage.TreeEntry {
	t.Helper()
	ctx := context.Background()
	drive, err := s.storageService.EnsureUserDrive(ctx, owner, "Fixture")
	if err != nil {
		t.Fatal(err)
	}
	record, err := s.storageService.PrepareUserData(ctx, owner, filePath, content, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	entry := storage.TreeEntry{ID: record.ID, Path: filePath, Name: path.Base(filePath), Kind: storage.TreeFile, FileID: record.ID, Size: record.Size, CreatedAt: record.CreatedAt, ContentType: record.ContentType, Checksum: record.Checksum}
	result, err := s.storageService.ApplyDriveOperation(ctx, owner, "Fixture", drive.RevisionNo, uuid.New(), "upload", "test fixture", storage.TreeOperation{Action: "upload", Additions: []storage.TreeEntry{entry}}, []storage.FileRecord{*record})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range result.Items {
		if item.Path == filePath {
			return item
		}
	}
	t.Fatalf("uploaded file missing from operation result: path=%q result=%+v", filePath, result)
	return storage.TreeEntry{}
}

func driveEnvelopeData(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v: %s", err, response.Body.String())
	}
	return envelope.Data
}

func requestDriveAPI(t *testing.T, s *Server, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	s.Router().ServeHTTP(response, request)
	return response
}

func TestPersonalDriveTreeHTTPConflictSemantics(t *testing.T) {
	s := fixServer(t)
	_, token := fixUser(t, s, "tree-http@hsoj.local")
	upload := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/entries", token,
		`{"expectedRevision":0,"files":[{"name":"folder/a.txt","content":"bytes","contentType":"text/plain"}]}`)
	if upload.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", upload.Code, upload.Body.String())
	}
	listed := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries?path=folder", token, "")
	if listed.Code != http.StatusOK {
		t.Fatalf("list: %d %s", listed.Code, listed.Body.String())
	}
	data := driveEnvelopeData(t, listed)
	items := data["items"].([]any)
	fileID := items[0].(map[string]any)["id"].(string)

	stale := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/operations", token,
		`{"expectedRevision":0,"action":"mkdir","name":"stale"}`)
	if stale.Code != http.StatusConflict || !strings.Contains(stale.Body.String(), `"code":"drive_revision_conflict"`) {
		t.Fatalf("stale revision must be distinguishable: %d %s", stale.Code, stale.Body.String())
	}
	collision := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/operations", token,
		fmt.Sprintf(`{"expectedRevision":1,"action":"copy","entryIds":[%q],"destinationPath":"folder"}`, fileID))
	if collision.Code != http.StatusConflict || !strings.Contains(collision.Body.String(), `"code":"path_exists"`) {
		t.Fatalf("collision must offer explicit replacement: %d %s", collision.Code, collision.Body.String())
	}
	mkdir := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/operations", token, `{"expectedRevision":1,"action":"mkdir","name":"child"}`)
	if mkdir.Code != http.StatusOK {
		t.Fatalf("mkdir: %d %s", mkdir.Code, mkdir.Body.String())
	}
	root := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries", token, "")
	rootItems := driveEnvelopeData(t, root)["items"].([]any)
	var childID string
	for _, raw := range rootItems {
		item := raw.(map[string]any)
		if item["name"] == "child" {
			childID = item["id"].(string)
		}
	}
	cycle := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/operations", token,
		fmt.Sprintf(`{"expectedRevision":2,"action":"move","entryIds":[%q],"destinationPath":"child"}`, childID))
	if cycle.Code != http.StatusBadRequest || !strings.Contains(cycle.Body.String(), `"code":"invalid_destination"`) {
		t.Fatalf("cycle must not be treated as an overwrite collision: %d %s", cycle.Code, cycle.Body.String())
	}
}

func TestPersonalDriveShareCapabilityAndRevocation(t *testing.T) {
	s := fixServer(t)
	_, ownerToken := fixUser(t, s, "share-owner@hsoj.local")
	_, otherToken := fixUser(t, s, "share-other@hsoj.local")
	upload := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/entries", ownerToken,
		`{"expectedRevision":0,"files":[{"name":"private-name.txt","content":"share bytes","contentType":"text/plain"}]}`)
	if upload.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", upload.Code, upload.Body.String())
	}
	listed := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries", ownerToken, "")
	entryID := driveEnvelopeData(t, listed)["items"].([]any)[0].(map[string]any)["id"].(string)
	created := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/shares", ownerToken,
		fmt.Sprintf(`{"entryIds":[%q],"password":"secret-pass-123"}`, entryID))
	if created.Code != http.StatusCreated {
		t.Fatalf("create share: %d %s", created.Code, created.Body.String())
	}
	shareData := driveEnvelopeData(t, created)
	shareID := shareData["id"].(string)
	shareURL := shareData["url"].(string)
	if !shareData["passwordRequired"].(bool) || !strings.HasPrefix(shareURL, "/file-shares/") {
		t.Fatalf("unexpected owner share: %+v", shareData)
	}
	shareToken := strings.TrimPrefix(shareURL, "/file-shares/")
	apiShareURL := "/personal/shares/" + shareToken
	public := requestDriveAPI(t, s, http.MethodGet, apiShareURL, "", "")
	if public.Code != http.StatusOK || strings.Contains(public.Body.String(), "private-name.txt") || !strings.Contains(public.Body.String(), `"passwordRequired":true`) {
		t.Fatalf("protected capability metadata leaked names or was unavailable: %d %s", public.Code, public.Body.String())
	}
	badPassword := requestDriveAPI(t, s, http.MethodPost, apiShareURL+"/download", "", `{"password":"wrong-password"}`)
	if badPassword.Code != http.StatusForbidden || !strings.Contains(badPassword.Body.String(), `"code":"invalid_share_password"`) {
		t.Fatalf("wrong password: %d %s", badPassword.Code, badPassword.Body.String())
	}
	goodPassword := requestDriveAPI(t, s, http.MethodPost, apiShareURL+"/download", "", `{"password":"secret-pass-123"}`)
	if goodPassword.Code != http.StatusOK || goodPassword.Body.String() != "share bytes" || goodPassword.Header().Get("Referrer-Policy") != "no-referrer" || goodPassword.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("public download: %d headers=%v body=%q", goodPassword.Code, goodPassword.Header(), goodPassword.Body.String())
	}
	otherList := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/shares", otherToken, "")
	if otherList.Code != http.StatusOK || !strings.Contains(otherList.Body.String(), `"total":0`) {
		t.Fatalf("shares must be owner-filtered: %d %s", otherList.Code, otherList.Body.String())
	}
	revoke := requestDriveAPI(t, s, http.MethodPatch, "/personal/drive/shares/"+shareID, ownerToken, `{"revoked":true}`)
	if revoke.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", revoke.Code, revoke.Body.String())
	}
	if after := requestDriveAPI(t, s, http.MethodGet, apiShareURL, "", ""); after.Code != http.StatusNotFound {
		t.Fatalf("revoked share still visible: %d %s", after.Code, after.Body.String())
	}
	reenable := requestDriveAPI(t, s, http.MethodPatch, "/personal/drive/shares/"+shareID, ownerToken, `{"revoked":false}`)
	if reenable.Code != http.StatusOK {
		t.Fatalf("re-enable: %d %s", reenable.Code, reenable.Body.String())
	}
	if after := requestDriveAPI(t, s, http.MethodPost, apiShareURL+"/download", "", `{"password":"secret-pass-123"}`); after.Code != http.StatusOK {
		t.Fatalf("re-enabled share cannot download: %d %s", after.Code, after.Body.String())
	}
}

func TestDriveShareEndpointsRejectOversizedBodies(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "share-limits@hsoj.local")
	entry := createDriveFileForTest(t, s, owner, "share.txt", "bytes")
	createBody := fmt.Sprintf(`{"entryIds":[%q],"password":"%s"}`, entry.ID, strings.Repeat("x", (64<<10)+1))
	if w := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/shares", token, createBody); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized share create body: %d %s", w.Code, w.Body.String())
	}
	patchBody := fmt.Sprintf(`{"revoked":true,"reason":"%s"}`, strings.Repeat("x", (4<<10)+1))
	if w := requestDriveAPI(t, s, http.MethodPatch, "/personal/drive/shares/"+uuid.NewString(), token, patchBody); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized share update body: %d %s", w.Code, w.Body.String())
	}
	publicBody := fmt.Sprintf(`{"password":"%s"}`, strings.Repeat("x", 2<<10))
	if w := requestDriveAPI(t, s, http.MethodPost, "/personal/shares/"+uuid.NewString()+"/download", "", publicBody); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized public share body: %d %s", w.Code, w.Body.String())
	}
}
