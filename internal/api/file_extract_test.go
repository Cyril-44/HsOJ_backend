package api

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ulikunitz/xz"
)

// uploadProblemFile uploads one raw file into the problem file space and
// returns its id.
func uploadProblemFile(t *testing.T, s *Server, slug, name, token, content string) string {
	t.Helper()
	body := &bytes.Buffer{}
	form := multipart.NewWriter(body)
	part, err := form.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/problems/"+slug+"/files", body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+token)
	record := httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusCreated {
		t.Fatalf("upload %s: %d %s", name, record.Code, record.Body.String())
	}
	var created struct {
		Data struct {
			Items []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	return created.Data.Items[0].ID
}

func listProblemFileNames(t *testing.T, s *Server, slug, token string) []string {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/problems/"+slug+"/files", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-Recaptcha-Token", "search")
	record := httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("list: %d %s", record.Code, record.Body.String())
	}
	var listed struct {
		Data struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(listed.Data.Items))
	for _, item := range listed.Data.Items {
		names = append(names, item.Name)
	}
	return names
}

func buildZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	buffer := &bytes.Buffer{}
	writer := zip.NewWriter(buffer)
	for name, content := range entries {
		w, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func buildZipWithEmptyDir(t *testing.T, directory string) []byte {
	t.Helper()
	buffer := &bytes.Buffer{}
	writer := zip.NewWriter(buffer)
	if _, err := writer.Create(strings.TrimSuffix(directory, "/") + "/"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func buildTarWithLateCorruptHeader(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	content := "valid first member"
	if err := writer.WriteHeader(&tar.Header{Name: "first.txt", Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buffer.Bytes()
	if len(raw) < 1024 {
		t.Fatal("tar writer emitted an unexpectedly short archive")
	}
	raw = append([]byte(nil), raw[:len(raw)-1024]...)
	badHeader := bytes.Repeat([]byte{'x'}, 512)
	raw = append(raw, badHeader...)
	return raw
}

func buildTarXZ(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for name, content := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	xw, err := xz.NewWriter(&compressed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := xw.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := xw.Close(); err != nil {
		t.Fatal(err)
	}
	return compressed.Bytes()
}

func buildTarGZ(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for name, content := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	gw := gzip.NewWriter(&compressed)
	if _, err := gw.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return compressed.Bytes()
}

func extractFile(t *testing.T, s *Server, slug, fileID, token string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/problems/"+slug+"/files/"+fileID+"/extract", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	record := httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	return record
}

func TestProblemFileExtract(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "extract-owner@hsoj.local")
	mustCreateProblem(t, s, ownerID, "extract-probe", uuid.Nil, true, false)

	// zip：嵌套目录 + 目录条目（跳过）。
	zipID := uploadProblemFile(t, s, "extract-probe", "pack.zip", ownerToken,
		string(buildZip(t, map[string]string{
			"cases/1.in": "1 2\n", "cases/1.ans": "3\n", "info.txt": "hi\n",
		})))
	record := extractFile(t, s, "extract-probe", zipID, ownerToken)
	if record.Code != http.StatusCreated {
		t.Fatalf("zip extract: %d %s", record.Code, record.Body.String())
	}
	names := listProblemFileNames(t, s, "extract-probe", ownerToken)
	joined := strings.Join(names, "\n")
	for _, want := range []string{"pack.zip", "pack/cases/1.in", "pack/cases/1.ans", "pack/info.txt"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("zip entries missing %q in %v", want, names)
		}
	}

	// tar.gz 解到档名子目录；再解 tar.xz。
	gzID := uploadProblemFile(t, s, "extract-probe", "data.tar.gz", ownerToken,
		string(buildTarGZ(t, map[string]string{"a.in": "7\n"})))
	if record := extractFile(t, s, "extract-probe", gzID, ownerToken); record.Code != http.StatusCreated {
		t.Fatalf("tar.gz extract: %d %s", record.Code, record.Body.String())
	}
	xzID := uploadProblemFile(t, s, "extract-probe", "data.txz", ownerToken,
		string(buildTarXZ(t, map[string]string{"b.in": "8\n"})))
	if record := extractFile(t, s, "extract-probe", xzID, ownerToken); record.Code != http.StatusCreated {
		t.Fatalf("tar.xz extract: %d %s", record.Code, record.Body.String())
	}
	names = listProblemFileNames(t, s, "extract-probe", ownerToken)
	joined = strings.Join(names, "\n")
	if !strings.Contains(joined, "data/a.in") || !strings.Contains(joined, "data/b.in") {
		t.Fatalf("tar extracts missing: %v", names)
	}

	// zip-slip：穿越条目被跳过，其余正常。
	slipID := uploadProblemFile(t, s, "extract-probe", "slip.zip", ownerToken,
		string(buildZip(t, map[string]string{"../../escape.sh": "x", "ok.txt": "y"})))
	record = extractFile(t, s, "extract-probe", slipID, ownerToken)
	if record.Code != http.StatusCreated {
		t.Fatalf("slip extract: %d %s", record.Code, record.Body.String())
	}
	var slipped struct {
		Data struct {
			Skipped int `json:"skipped"`
		} `json:"data"`
	}
	json.Unmarshal(record.Body.Bytes(), &slipped)
	if slipped.Data.Skipped < 1 {
		t.Fatalf("zip-slip entry should be skipped: %s", record.Body.String())
	}
	names = listProblemFileNames(t, s, "extract-probe", ownerToken)
	for _, name := range names {
		if strings.Contains(name, "..") || strings.Contains(name, "escape") {
			t.Fatalf("zip-slip escaped: %v", names)
		}
	}

	// 非档格式 400。
	badID := uploadProblemFile(t, s, "extract-probe", "plain.txt", ownerToken, "not an archive")
	if record := extractFile(t, s, "extract-probe", badID, ownerToken); record.Code != http.StatusBadRequest {
		t.Fatalf("plain extract should 400: %d %s", record.Code, record.Body.String())
	}
}

func TestProblemFileExtractPreservesEmptyDirectoriesAndRejectsLateCorruptionAtomically(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "extract-empty-owner@hsoj.local")
	mustCreateProblem(t, s, ownerID, "extract-empty", uuid.Nil, true, false)

	emptyID := uploadProblemFile(t, s, "extract-empty", "empty.zip", ownerToken, string(buildZipWithEmptyDir(t, "nested")))
	response := extractFile(t, s, "extract-empty", emptyID, ownerToken)
	if response.Code != http.StatusCreated {
		t.Fatalf("empty directory extraction: %d %s", response.Code, response.Body.String())
	}
	foundNestedMarker := false
	for _, file := range s.storageService.ProblemFiles("extract-empty") {
		if file.Path == "empty/nested/.keep" {
			foundNestedMarker = true
		}
	}
	if !foundNestedMarker {
		t.Fatalf("empty directory was not persisted in the problem manifest: %+v", s.storageService.ProblemFiles("extract-empty"))
	}

	beforeFiles := s.storageService.ProblemFiles("extract-empty")
	beforeHistory, err := s.problemService.History(ownerID, "extract-empty", "files", 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	lateID := uploadProblemFile(t, s, "extract-empty", "late.tar", ownerToken, string(buildTarWithLateCorruptHeader(t)))
	filesWithArchive := s.storageService.ProblemFiles("extract-empty")
	historyWithArchive, err := s.problemService.History(ownerID, "extract-empty", "files", 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	response = extractFile(t, s, "extract-empty", lateID, ownerToken)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("late tar corruption: %d %s", response.Code, response.Body.String())
	}
	if after := s.storageService.ProblemFiles("extract-empty"); len(after) != len(filesWithArchive) {
		t.Fatalf("late archive corruption committed a prefix: before=%d after=%d", len(filesWithArchive), len(after))
	}
	afterHistory, err := s.problemService.History(ownerID, "extract-empty", "files", 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	if afterHistory.Total != historyWithArchive.Total || historyWithArchive.Total <= beforeHistory.Total || len(beforeFiles) >= len(filesWithArchive) {
		t.Fatalf("late archive corruption appended history: before=%+v withArchive=%+v after=%+v", beforeHistory, historyWithArchive, afterHistory)
	}
}

func TestProblemFileReferenceIntegrity(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "ref-owner@hsoj.local")
	mustCreateProblem(t, s, ownerID, "ref-probe", uuid.Nil, true, false)

	inID := uploadProblemFile(t, s, "ref-probe", "1.in", ownerToken, "1 2\n")
	ansID := uploadProblemFile(t, s, "ref-probe", "1.ans", ownerToken, "3\n")

	// 草稿引用两个文件 → 删除被 409 + 引用详情。
	draft := `{"subtaskMode":false,"groups":[{"name":"default","cases":[{"type":"traditional","input":{"fileId":"` + inID + `"},"expectedOutput":{"fileId":"` + ansID + `"}}]}]}`
	record := patchEditorJSON(t, s, "ref-probe", ownerToken, `{"testdata":`+draft+`}`)
	if record.Code != http.StatusOK {
		t.Fatalf("draft save: %d %s", record.Code, record.Body.String())
	}
	request := httptest.NewRequest(http.MethodDelete, "/problems/ref-probe/files/"+inID, nil)
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusConflict || !strings.Contains(record.Body.String(), "file_in_use") {
		t.Fatalf("referenced delete must 409: %d %s", record.Code, record.Body.String())
	}
	if !strings.Contains(record.Body.String(), `"role":"input"`) || !strings.Contains(record.Body.String(), `"source":"draft"`) {
		t.Fatalf("reference details missing: %s", record.Body.String())
	}

	// 未引用的旧记录在同路径上传时被自动清理（云盘替换语义）。
	oldID := uploadProblemFile(t, s, "ref-probe", "loose.txt", ownerToken, "old")
	uploadProblemFile(t, s, "ref-probe", "loose.txt", ownerToken, "new")
	names := listProblemFileNames(t, s, "ref-probe", ownerToken)
	count := 0
	for _, name := range names {
		if name == "loose.txt" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("same-path replace must leave exactly one record (%d): %v", count, names)
	}
	_ = oldID

	// 解除引用（保存空草稿）后可删除。
	record = patchEditorJSON(t, s, "ref-probe", ownerToken, `{"testdata":{"subtaskMode":false,"groups":[]}}`)
	if record.Code != http.StatusOK {
		t.Fatalf("clear draft: %d %s", record.Code, record.Body.String())
	}
	request = httptest.NewRequest(http.MethodDelete, "/problems/ref-probe/files/"+inID, nil)
	request.Header.Set("Authorization", "Bearer "+ownerToken)
	record = httptest.NewRecorder()

	withTestEditorVersion(s, request)
	s.Router().ServeHTTP(record, request)
	if record.Code != http.StatusOK {
		t.Fatalf("unreferenced delete must succeed: %d %s", record.Code, record.Body.String())
	}
}

// 题目文件空间的「输入链接」上传：服务端拉取 URL 存进文件树。
func TestProblemFileImportFromURL(t *testing.T) {
	responses := map[string]stubResponse{
		"https://s.ee/cases/9.in": {status: 200, headers: map[string]string{"Content-Type": "application/octet-stream"}, body: "1 2\n"},
		"https://s.ee/x":          {status: 200, headers: map[string]string{"Content-Type": "application/octet-stream"}, body: "x"},
	}
	s, token := importFixture(t, &importStub{responses: responses}, true)
	owner, _, err := s.auth.Register("pf-import@hsoj.local", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	mustCreateProblem(t, s, owner.ID, "pf-import", uuid.Nil, true, false)

	importReq := func(body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/problems/pf-import/files/import", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("X-Recaptcha-Token", "problem_write")
		recorder := httptest.NewRecorder()

		withTestEditorVersion(s, request)
		s.Router().ServeHTTP(recorder, request)
		return recorder
	}
	record := importReq(`{"url":"https://s.ee/cases/9.in","dir":"cases"}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("import: %d %s", record.Code, record.Body.String())
	}
	if !strings.Contains(record.Body.String(), `"path":"cases/9.in"`) {
		t.Fatalf("imported path: %s", record.Body.String())
	}
	listed := listProblemFileNames(t, s, "pf-import", token)
	if !strings.Contains(strings.Join(listed, "\n"), "cases/9.in") {
		t.Fatalf("tree missing import: %v", listed)
	}

	// 路径穿越名称拒绝。
	record = importReq(`{"url":"https://s.ee/x","name":"../escape"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("traversal must 400: %d %s", record.Code, record.Body.String())
	}
}
