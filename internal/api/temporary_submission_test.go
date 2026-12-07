package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/judge"
)

func temporaryUpload(t *testing.T, server *Server, token string, files map[string]string, urls string) []judge.TemporaryFile {
	t.Helper()
	response := temporaryUploadResponse(t, server, token, files, urls)
	if response.Code != 201 {
		t.Fatal(response.Code, response.Body.String())
	}
	var envelope struct {
		Data struct {
			Items []temporaryUploadedFile `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	result := []judge.TemporaryFile{}
	for _, file := range envelope.Data.Items {
		if len(file.Preview) > 1024 {
			t.Fatal("unbounded preview")
		}
		result = append(result, judge.TemporaryFile{Name: file.Name, FileID: uuid.MustParse(file.FileID)})
	}
	return result
}
func temporaryUploadResponse(t *testing.T, server *Server, token string, files map[string]string, urls string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if urls != "" {
		if err := writer.WriteField("urls", urls); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		part, err := writer.CreateFormFile("files", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "/submissions/temporary/files", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	server.Router().ServeHTTP(response, request)
	return response
}
func TestTemporaryMultipartPrivacyResultsAndIdempotency(t *testing.T) {
	server := fixServer(t)
	owner, token := fixUser(t, server, "temporary-owner@example.com")
	_, otherToken := fixUser(t, server, "temporary-other@example.com")
	before := len(server.problemService.ListProblems(owner))
	files := temporaryUpload(t, server, token, map[string]string{"main.py": "print(2)", "one.in": strings.Repeat("1", 2048), "one.out": "2\n", "empty.in": "", "empty.out": ""}, "")
	metadata := temporaryMetadata{Language: "python/3", TemporaryInput: judge.TemporaryInput{TypeCode: "traditional", TimeLimitMS: 120000, Files: files}}
	for _, file := range files {
		if file.Name == "main.py" {
			metadata.SourceFileID = file.FileID
		}
	}
	raw, _ := json.Marshal(metadata)
	var view judge.SubmissionView
	for attempt := 0; attempt < 2; attempt++ {
		request := httptest.NewRequest("POST", "/submissions/temporary", bytes.NewReader(raw))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Idempotency-Key", "same-temporary-request")
		response := httptest.NewRecorder()
		server.Router().ServeHTTP(response, request)
		if response.Code != 202 {
			t.Fatal(response.Code, response.Body.String())
		}
		var envelope struct {
			Data judge.SubmissionView `json:"data"`
		}
		json.Unmarshal(response.Body.Bytes(), &envelope)
		if attempt == 0 {
			view = envelope.Data
		} else if view.ID != envelope.Data.ID {
			t.Fatal("multipart replay queued twice")
		}
	}
	if !view.Temporary || view.ProblemID != uuid.Nil || view.ProblemSlug != "" || len(server.problemService.ListProblems(owner)) != before {
		t.Fatal("temporary request touched the problem catalog")
	}
	// The memory fixture captures the queued job through its revision metadata.
	details, err := server.judgeService.View(owner, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Build a rejudge job to inspect the same pinned testcase references without publishing.
	var pinned judge.Job
	if _, err := server.judgeService.Rejudge(context.Background(), owner, view.ID, "inspect temporary fixture", func(_ context.Context, j judge.Job) error { pinned = j; return nil }); err != nil {
		t.Fatal(err)
	}
	details, err = server.judgeService.View(owner, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	result := judge.JobResult{JobID: pinned.JobID, RunID: pinned.RunID, Attempt: 2, Verdict: "accepted", CaseCount: 2, CaseResults: []judge.CaseResult{}}
	for i, item := range pinned.Tests {
		ref := seedJudgeResultArtifact(t, server, owner, "", pinned.JobID, pinned.RunID, 2, item.CaseID, "output", "2\n")
		result.CaseResults = append(result.CaseResults, judge.CaseResult{JobID: pinned.JobID, RunID: pinned.RunID, CaseID: item.CaseID, CaseNo: i + 1, Verdict: "accepted", OutputFile: ref})
	}
	if err := server.judgeService.ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	preview := fmt.Sprintf("/submissions/%s/revisions/%s/cases/%s/previews", view.ID, details.CurrentRevision.ID, pinned.Tests[1].CaseID)
	response := doJSON(t, server, "GET", preview, token, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"truncated":true`) || !strings.Contains(response.Body.String(), `"status":"ready"`) {
		t.Fatal("temporary previews missing", response.Code, response.Body.String())
	}
	if response := doJSON(t, server, "GET", "/submissions/"+view.ID.String(), otherToken, ""); response.Code != 403 {
		t.Fatal("temporary submission was public", response.Code)
	}
	if response := doJSON(t, server, "GET", "/submissions?scope=public&page=1", token, ""); strings.Contains(response.Body.String(), view.ID.String()) {
		t.Fatal("temporary submission entered public list")
	}
	for _, query := range []string{"sort=unknown:asc&problemSlug=task", "sort=maxTimeMs:asc", "sort=maxTimeMs:asc,maxTimeMs:desc&problemSlug=task"} {
		if response := doJSON(t, server, "GET", "/submissions?"+query, token, ""); response.Code != 400 {
			t.Fatal("invalid sort was ignored", query, response.Code)
		}
	}
	metadata.Files = nil
	bad, _ := json.Marshal(metadata)
	if response := doJSON(t, server, "POST", "/submissions/temporary", token, string(bad)); response.Code != 400 {
		t.Fatal("incomplete pair accepted", response.Code)
	}
}

func TestTemporaryLinkZipAndInvalidBatches(t *testing.T) {
	server := fixServer(t)
	_, token := fixUser(t, server, "temporary-zip@example.com")
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for name, content := range map[string]string{"main.cpp": "int main(){}", "1.in": "", "1.out": "", "checker.cpp": "int main(){}"} {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		file.Write([]byte(content))
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	link := "https://zip4.tempfilestorage.link/public/fixture/tests.zip"
	stub := &importStub{responses: map[string]stubResponse{link: {status: 200, headers: map[string]string{"Content-Type": "application/zip"}, body: archive.String()}}}
	server.importTransport = stub
	files := temporaryUpload(t, server, token, nil, `[{"url":"`+link+`"}]`)
	if len(files) != 4 || len(stub.calls) != 1 {
		t.Fatal("ZIP link did not import in one batch")
	}
	for _, file := range files {
		record, err := server.storageService.Record(file.FileID.String())
		if err != nil || string(record.Category) != "userdata" || record.ProblemSlug != "" {
			t.Fatal("temporary file entered public or problem storage", err)
		}
	}
	for name, content := range map[string]string{"../secret.in": "bad", "broken.zip": "not a zip"} {
		if response := temporaryUploadResponse(t, server, token, map[string]string{name: content}, ""); response.Code != 400 {
			t.Fatalf("%s: %d", name, response.Code)
		}
	}
	var badArchive bytes.Buffer
	badZip := zip.NewWriter(&badArchive)
	entry, _ := badZip.Create("../outside.in")
	entry.Write([]byte("bad"))
	badZip.Close()
	if response := temporaryUploadResponse(t, server, token, map[string]string{"bad.zip": badArchive.String()}, ""); response.Code != 400 {
		t.Fatal("archive path accepted", response.Code)
	}
	if response := temporaryUploadResponse(t, server, token, nil, `[{"url":"http://127.0.0.1/private"}]`); response.Code != 400 {
		t.Fatal("invalid link accepted", response.Code)
	}
	if len(stub.calls) != 1 {
		t.Fatal("invalid URL reached network")
	}
	if response := doJSON(t, server, "POST", "/submissions/temporary", token, `{"language":"cpp/17","source":"int main(){}","typeCode":"traditional"}`); response.Code != 400 {
		t.Fatal("source without test data accepted")
	}
}

func TestTemporaryEditorHTTPAcceptsFullCodeWithoutSourceUpload(t *testing.T) {
	s := fixServer(t)
	_, token := fixUser(t, s, "temporary-editor@example.com")
	files := temporaryUpload(t, s, token, map[string]string{"1.in": "1", "1.out": "2"}, "")
	code := "print(2)\n#" + strings.Repeat("\\", 300000) + "EDITOR-TAIL"
	raw, _ := json.Marshal(map[string]any{"language": "python/3", "typeCode": "traditional", "source": code, "files": files})
	response := doJSON(t, s, "POST", "/submissions/temporary", token, string(raw))
	if response.Code != 202 {
		t.Fatal(response.Code, response.Body.String())
	}
	var result struct {
		Data judge.SubmissionView `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.Source == nil || *result.Data.Source != code {
		t.Fatal("HTTP source did not retain complete editor contents")
	}
}
