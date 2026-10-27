package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/judge"
)

func temporaryRequest(t *testing.T, token, key, metadata string, files map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("metadata", metadata); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		part, err := writer.CreateFormFile("files", name)
		if err != nil {
			t.Fatal(err)
		}
		part.Write([]byte(content))
	}
	writer.Close()
	request := httptest.NewRequest("POST", "/submissions/temporary", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Idempotency-Key", key)
	return request
}
func TestTemporaryMultipartPrivacyResultsAndIdempotency(t *testing.T) {
	server := fixServer(t)
	owner, token := fixUser(t, server, "temporary-owner@example.com")
	_, otherToken := fixUser(t, server, "temporary-other@example.com")
	before := len(server.problemService.ListProblems(owner))
	metadata := `{"language":"python/3","source":"print(2)","timeLimitMs":120000,"memoryLimitKb":262144,"checker":"token","cases":[{"name":"one","input":"one.in","answer":"one.out"},{"name":"empty","input":"empty.in","answer":"empty.out"}]}`
	files := map[string]string{"one.in": strings.Repeat("1", 2048), "one.out": "2\n", "empty.in": "", "empty.out": ""}
	var view judge.SubmissionView
	for attempt := 0; attempt < 2; attempt++ {
		request := temporaryRequest(t, token, "same-temporary-request", metadata, files)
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
		result.CaseResults = append(result.CaseResults, judge.CaseResult{JobID: pinned.JobID, RunID: pinned.RunID, CaseID: item.CaseID, CaseNo: i + 1, Verdict: "accepted", Output: "2\n"})
	}
	if err := server.judgeService.ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	preview := fmt.Sprintf("/submissions/%s/revisions/%s/cases/%s/previews", view.ID, details.CurrentRevision.ID, pinned.Tests[0].CaseID)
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
	bad := temporaryRequest(t, token, "missing-file", metadata, map[string]string{"one.in": "1"})
	rec := httptest.NewRecorder()

	server.Router().ServeHTTP(rec, bad)
	if rec.Code != 400 {
		t.Fatal("incomplete pair accepted", rec.Code)
	}
}
