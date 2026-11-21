package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func driveBatchRequest(t *testing.T, s *Server, token, method, requestPath, body, captcha string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, requestPath, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	if captcha != "" {
		r.Header.Set("X-Recaptcha-Token", captcha)
	}
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	return w
}

func driveBatchZIP(t *testing.T, body []byte) *zip.Reader {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("read ZIP: %v", err)
	}
	return archive
}

func findDriveEntryID(t *testing.T, s *Server, token, name string) string {
	t.Helper()
	page := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries", token, "")
	if page.Code != http.StatusOK {
		t.Fatalf("list drive root: %d %s", page.Code, page.Body.String())
	}
	for _, raw := range driveEnvelopeData(t, page)["items"].([]any) {
		entry := raw.(map[string]any)
		if entry["name"] == name {
			return entry["id"].(string)
		}
	}
	t.Fatalf("drive entry %q was not listed: %s", name, page.Body.String())
	return ""
}

func TestBatchDownloadPreservesEmptyDriveAndManualDirectories(t *testing.T) {
	s, token, calls := captchaBatchServer(t)
	create := driveBatchRequest(t, s, token, http.MethodPost, "/personal/drive/operations",
		`{"expectedRevision":0,"action":"mkdir","name":"empty"}`, "file_write")
	if create.Code != http.StatusOK {
		t.Fatalf("create empty folder: %d %s", create.Code, create.Body.String())
	}
	emptyID := findDriveEntryID(t, s, token, "empty")
	selection, _ := json.Marshal(map[string]any{"driveEntryIds": []string{emptyID}})
	before := calls.Load()
	w := driveBatchRequest(t, s, token, http.MethodPost, "/personal/files/download-batch", string(selection), "file_download")
	if w.Code != http.StatusOK || calls.Load()-before != 1 {
		t.Fatalf("download empty drive folder: %d checks=%d %s", w.Code, calls.Load()-before, w.Body.String())
	}
	archive := driveBatchZIP(t, w.Body.Bytes())
	if len(archive.File) != 1 || archive.File[0].Name != "empty/" || !archive.File[0].FileInfo().IsDir() {
		t.Fatalf("empty drive folder missing from ZIP: %+v", archive.File)
	}

	w = driveBatchRequest(t, s, token, http.MethodPost, "/personal/files/download-batch",
		`{"entries":[{"name":"manual-empty","directory":true}]}`, "file_download")
	if w.Code != http.StatusOK {
		t.Fatalf("manual empty folder download: %d %s", w.Code, w.Body.String())
	}
	archive = driveBatchZIP(t, w.Body.Bytes())
	if len(archive.File) != 1 || archive.File[0].Name != "manual-empty/" || !archive.File[0].FileInfo().IsDir() {
		t.Fatalf("manual empty folder missing from ZIP: %+v", archive.File)
	}
}

func TestBatchDownloadFolderKeepsNestedEmptyDirectory(t *testing.T) {
	s, token, _ := captchaBatchServer(t)
	create := driveBatchRequest(t, s, token, http.MethodPost, "/personal/drive/operations",
		`{"expectedRevision":0,"action":"mkdir","name":"folder"}`, "file_write")
	if create.Code != http.StatusOK {
		t.Fatalf("create root folder: %d %s", create.Code, create.Body.String())
	}
	upload := driveBatchRequest(t, s, token, http.MethodPost, "/personal/drive/entries",
		`{"expectedRevision":1,"files":[{"name":"folder/subdir/present.txt","content":"file bytes"}]}`, "file_write")
	if upload.Code != http.StatusCreated {
		t.Fatalf("upload nested file: %d %s", upload.Code, upload.Body.String())
	}
	create = driveBatchRequest(t, s, token, http.MethodPost, "/personal/drive/operations",
		`{"expectedRevision":2,"action":"mkdir","destinationPath":"folder","name":"nested-empty"}`, "file_write")
	if create.Code != http.StatusOK {
		t.Fatalf("create nested empty folder: %d %s", create.Code, create.Body.String())
	}
	folderID := findDriveEntryID(t, s, token, "folder")
	selection, _ := json.Marshal(map[string]any{"driveEntryIds": []string{folderID}})
	w := driveBatchRequest(t, s, token, http.MethodPost, "/personal/files/download-batch", string(selection), "file_download")
	if w.Code != http.StatusOK {
		t.Fatalf("download folder tree: %d %s", w.Code, w.Body.String())
	}
	archive := driveBatchZIP(t, w.Body.Bytes())
	want := map[string]bool{
		"folder/": false, "folder/subdir/": false,
		"folder/nested-empty/": false, "folder/subdir/present.txt": false,
	}
	for _, entry := range archive.File {
		if _, ok := want[entry.Name]; !ok {
			t.Errorf("unexpected archive entry %q", entry.Name)
			continue
		}
		want[entry.Name] = true
		if entry.Name == "folder/subdir/present.txt" {
			reader, err := entry.Open()
			if err != nil {
				t.Fatal(err)
			}
			content, err := io.ReadAll(reader)
			reader.Close()
			if err != nil || string(content) != "file bytes" {
				t.Fatalf("read archived file: %q %v", content, err)
			}
		} else if !entry.FileInfo().IsDir() {
			t.Errorf("expected ZIP directory %q", entry.Name)
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("missing archive entry %q", name)
		}
	}
}

func TestBatchDownloadRejectsUnsafeManualDirectory(t *testing.T) {
	s, token, _ := captchaBatchServer(t)
	w := driveBatchRequest(t, s, token, http.MethodPost, "/personal/files/download-batch",
		fmt.Sprintf(`{"entries":[{"name":%q,"directory":true}]}`, "../escape"), "file_download")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unsafe directory path: %d %s", w.Code, w.Body.String())
	}
}

func TestDriveExtractFileAncestorConflictDoesNotPublishPrefix(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "extract-path-conflict@hsoj.local")
	var source bytes.Buffer
	archive := zip.NewWriter(&source)
	for name, content := range map[string]string{"a": "parent file", "a/b": "child file"} {
		entry, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	pack := createDriveFileForTest(t, s, owner, "collision.zip", source.String())
	w := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/operations", token,
		fmt.Sprintf(`{"expectedRevision":1,"action":"extract","entryIds":[%q],"replace":true}`, pack.ID))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"path_exists"`) {
		t.Fatalf("extract with same-batch file ancestor must reject atomically: %d %s", w.Code, w.Body.String())
	}
	page := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries", token, "")
	history := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/history", token, "")
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `"total":1`) ||
		history.Code != http.StatusOK || !strings.Contains(history.Body.String(), `"total":1`) {
		t.Fatalf("failed extraction published a prefix: entries=%s history=%s", page.Body.String(), history.Body.String())
	}
}
