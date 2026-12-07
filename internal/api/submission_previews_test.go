package api

import (
	"context"
	"encoding/json"
	"fmt"
	contract "hsoj/api"
	"hsoj/internal/storage"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
)

func TestSubmissionCasePreviewsAreBoundedAuthorizedAndReadOnly(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "case-preview-owner@example.com")
	viewer, viewerToken := fixUser(t, s, "case-preview-viewer@example.com")
	p, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		Slug: "case-preview", TypeCode: "traditional", Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}},
		Branches:  []problem.LocalizedContent{{Branch: "Default", Language: "en-US", Title: "Preview"}},
		Languages: []problem.ProblemLanguage{{Language: "python", Version: "3"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = publishStatement(s.problemService, owner, p.Slug, p.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	input := strings.Repeat("i", 1023) + "题" + strings.Repeat("tail", 1000)
	answer := strings.Repeat("a", 2048)
	publishTestdataFixture(t, s, owner, p.Slug, "traditional", []problem.DraftGroup{{Name: "all", ScoringType: "sum", Score: 100, Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: input}, ExpectedOutput: problem.Asset{Text: answer}}}}})
	var job judge.Job
	open := true
	view, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{Actor: viewer, ProblemSlug: p.Slug, Language: "python/3", SourceText: "print(42)", OpenSource: &open, Public: &open, IdempotencyKey: "preview-fixture"}, func(_ context.Context, value judge.Job) error { job = value; return nil })
	if err != nil {
		t.Fatal(err)
	}
	outputRef := seedJudgeResultArtifact(t, s, viewer, p.Slug, job.JobID, job.RunID, job.Attempt, job.Tests[0].CaseID, "output", strings.Repeat("o", 4096))
	stderrRef := seedJudgeResultArtifact(t, s, viewer, p.Slug, job.JobID, job.RunID, job.Attempt, job.Tests[0].CaseID, "stderr", "stderr diagnostic")
	checkerRef := seedJudgeResultArtifact(t, s, viewer, p.Slug, job.JobID, job.RunID, job.Attempt, job.Tests[0].CaseID, "checkerOutput", "checker diagnostic")
	if err = s.judgeService.ApplyResult(judge.JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, Verdict: "runtime_error", CaseCount: 1, CaseResults: []judge.CaseResult{{JobID: job.JobID, RunID: job.RunID, CaseID: job.Tests[0].CaseID, CaseNo: 1, Verdict: "runtime_error", Message: "stderr diagnostic", CheckerMessage: "checker diagnostic", StderrFile: stderrRef, OutputFile: outputRef, CheckerOutputFile: checkerRef}}}); err != nil {
		t.Fatal(err)
	}
	path := "/submissions/" + view.ID.String() + "/revisions/" + view.CurrentRevisionID.String() + "/cases/" + job.Tests[0].CaseID + "/previews"
	read := func(access string) map[string]caseFilePreview {
		r := doJSON(t, s, http.MethodGet, path, access, "")
		if r.Code != http.StatusOK {
			t.Fatalf("preview: %d %s", r.Code, r.Body.String())
		}
		if !strings.Contains(r.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("preview was cacheable")
		}
		var response struct {
			Data struct {
				Artifacts map[string]caseFilePreview `json:"artifacts"`
			} `json:"data"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Data.Artifacts
	}
	result := read(token)
	for _, kind := range []string{"input", "answer", "output"} {
		a := result[kind]
		if a.Status != "ready" || a.Preview == nil || len(*a.Preview) > 1024 || !utf8.ValidString(*a.Preview) || !a.Truncated {
			t.Fatalf("%s preview invalid: %+v", kind, a)
		}
	}
	if len(*result["input"].Preview) != 1023 || result["input"].Bytes != int64(len(input)) || *result["answer"].Preview != strings.Repeat("a", 1024) {
		t.Fatal("preview byte boundary or full size changed")
	}
	if !result["input"].Downloadable || !result["answer"].Downloadable || result["output"].Downloadable {
		t.Fatalf("download availability was not limited to pinned testdata: %+v", result)
	}
	denied := read(viewerToken)
	if denied["input"].Status != "forbidden" || denied["input"].Preview != nil || denied["answer"].Preview != nil || denied["output"].Status != "forbidden" || denied["output"].Preview != nil || denied["stderr"].Status != "forbidden" || denied["stderr"].Preview != nil {
		t.Fatal("open-source viewing exposed testcase or output data")
	}
	if denied["checkerOutput"].Status != "ready" || denied["checkerOutput"].Preview == nil || *denied["checkerOutput"].Preview != "checker diagnostic" {
		t.Fatal("checker diagnostics were hidden with contestant output")
	}
	ownerView, err := s.judgeService.View(owner, view.ID)
	if err != nil || ownerView.CurrentRevision.CaseResults[0].Artifacts.Output == nil {
		t.Fatalf("owner output descriptor unavailable: %v", err)
	}
	outputID := ownerView.CurrentRevision.CaseResults[0].Artifacts.Output.FileID.String()
	for _, route := range []string{"/personal/files/" + outputID + "/raw", "/personal/files/" + outputID + "/download-url"} {
		response := doJSON(t, s, http.MethodGet, route, viewerToken, "")
		if response.Code != http.StatusForbidden {
			t.Fatalf("remembered output UUID bypassed policy at %s: %d", route, response.Code)
		}
	}
	batchBody, _ := json.Marshal(map[string]any{"entries": []map[string]string{{"name": "output.txt", "fileId": outputID}}})
	batchRequest := httptest.NewRequest(http.MethodPost, "/personal/files/download-batch", strings.NewReader(string(batchBody)))
	batchRequest.Header.Set("Authorization", "Bearer "+viewerToken)
	batchResponse := httptest.NewRecorder()
	s.Router().ServeHTTP(batchResponse, batchRequest)
	if batchResponse.Code != http.StatusForbidden {
		t.Fatalf("remembered output UUID bypassed batch policy: %d %s", batchResponse.Code, batchResponse.Body.String())
	}
	for _, path := range []string{"/submissions/" + view.ID.String(), "/submissions/" + view.ID.String() + "/result", "/submissions/" + view.ID.String() + "/revisions"} {
		response := doJSON(t, s, http.MethodGet, path, viewerToken, "")
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(response.Body.String(), "stderr diagnostic") || strings.Contains(response.Body.String(), "\"output\"") {
			t.Fatalf("protected output escaped through %s: %d %s", path, response.Code, response.Body.String())
		}
	}
	downloadPath := strings.TrimSuffix(path, "/previews") + "/testdata/"
	for kind, want := range map[string]string{"input": input, "answer": answer} {
		r := doJSON(t, s, http.MethodGet, downloadPath+kind, token, "")
		if r.Code != http.StatusOK || r.Body.String() != want || !strings.Contains(r.Header().Get("Cache-Control"), "no-store") || !strings.Contains(r.Header().Get("Content-Disposition"), "attachment") {
			t.Fatalf("full %s download mismatch: status=%d bytes=%d", kind, r.Code, r.Body.Len())
		}
	}
	if r := doJSON(t, s, http.MethodGet, downloadPath+"input", viewerToken, ""); r.Code != http.StatusForbidden {
		t.Fatalf("viewer downloaded testdata while policy disabled: %d", r.Code)
	}
	acl, err := s.problemService.ACL(owner, p.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.problemService.SetTestdataDownloadsEnabled(owner, p.Slug, acl.RevisionNo, true, "enable submission testcase downloads"); err != nil {
		t.Fatal(err)
	}
	enabled := read(viewerToken)
	if enabled["output"].Status != "ready" || enabled["output"].Preview == nil || enabled["stderr"].Status != "ready" || enabled["stderr"].Preview == nil {
		t.Fatalf("enabled testcase policy did not reveal output channels: %+v", enabled)
	}
	if response := doJSON(t, s, http.MethodGet, "/personal/files/"+outputID+"/raw", viewerToken, ""); response.Code != http.StatusOK || response.Body.String() != strings.Repeat("o", 4096) {
		t.Fatalf("policy-authorized output UUID remained blocked: %d %s", response.Code, response.Body.String())
	}
	for kind, want := range map[string]string{"input": input, "answer": answer} {
		r := doJSON(t, s, http.MethodGet, downloadPath+kind, viewerToken, "")
		if r.Code != http.StatusOK || r.Body.String() != want {
			t.Fatalf("policy-authorized viewer could not download full %s: status=%d bytes=%d", kind, r.Code, r.Body.Len())
		}
	}
	acl, err = s.problemService.ACL(owner, p.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.problemService.SetTestdataDownloadsEnabled(owner, p.Slug, acl.RevisionNo, false, "revoke submission testcase downloads"); err != nil {
		t.Fatal(err)
	}
	if revoked := read(viewerToken); revoked["output"].Status != "forbidden" || revoked["output"].Preview != nil {
		t.Fatalf("revoked viewer retained output preview: %+v", revoked["output"])
	}
	if response := doJSON(t, s, http.MethodGet, "/personal/files/"+outputID+"/raw", viewerToken, ""); response.Code != http.StatusForbidden {
		t.Fatalf("revoked submitter retained output UUID access: %d", response.Code)
	}
	stored, err := s.judgeService.View(owner, view.ID)
	if err != nil || stored.CurrentRevision.CaseResults[0].Artifacts.Input.Preview != "" {
		t.Fatal("preview mutated the persisted revision")
	}
	if r := doJSON(t, s, http.MethodGet, path, "", ""); r.Code != 401 {
		t.Fatal("anonymous preview allowed")
	}
	for _, bad := range []string{
		strings.Replace(path, view.CurrentRevisionID.String(), uuid.NewString(), 1),
		strings.Replace(path, job.Tests[0].CaseID, uuid.NewString(), 1),
	} {
		if r := doJSON(t, s, http.MethodGet, bad, token, ""); r.Code != 404 {
			t.Fatalf("unrelated case was accepted: %d", r.Code)
		}
	}
	if op, ok := contract.Match("GET", "/submissions/{submissionId}/revisions/{revisionId}/cases/{caseId}/previews"); !ok || op.Captcha == nil || op.Captcha.Action != "file_read" {
		t.Fatal("preview lacks reusable read verification")
	}
	if op, ok := contract.Match("GET", "/submissions/{submissionId}/revisions/{revisionId}/cases/{caseId}/testdata/{kind}"); !ok || op.Captcha == nil || op.Captcha.Action != "file_download" {
		t.Fatal("submission testcase download lacks file_download verification")
	}
}

// Both files must start reading before either object can finish. Serial reads
// exhaust the request deadline; parallel range reads return both bounded previews.
func TestSubmissionPreviewsFetchInputAndAnswerConcurrently(t *testing.T) {
	var ranges atomic.Int32
	together := make(chan struct{})
	payload := strings.Repeat("x", 2048)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
			return
		}
		if r.Method == "PUT" {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			return
		}
		if r.Method == "HEAD" {
			return
		}
		if r.Method != "GET" || r.Header.Get("Range") != "bytes=0-1027" {
			t.Error("unexpected object read", r.Method, r.Header.Get("Range"))
			w.WriteHeader(400)
			return
		}
		if ranges.Add(1) == 2 {
			close(together)
		}
		select {
		case <-together:
		case <-r.Context().Done():
			return
		}
		http.ServeContent(w, r, "data", time.Unix(1, 0), strings.NewReader(payload))
	}))
	defer provider.Close()
	s := fixServer(t)
	owner, token := fixUser(t, s, "parallel-preview@example.com")
	objects, err := storage.New(strings.TrimPrefix(provider.URL, "http://"), "fixture", "fixture", "fixture", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.storageService = objects
	s.judgeService.SetObjectStore(objectStoreAdapter{service: objects})
	input, err := objects.PutNamed(context.Background(), storage.UserData, owner, "", "1.in", payload, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	answer, err := objects.PutNamed(context.Background(), storage.UserData, owner, "", "1.out", payload, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	var job judge.Job
	v, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{Actor: owner, Language: "python/3", Temporary: &judge.TemporaryInput{TypeCode: "traditional", Source: "print(2)", Files: []judge.TemporaryFile{{Name: "1.in", FileID: uuid.MustParse(input.ID)}, {Name: "1.out", FileID: uuid.MustParse(answer.ID)}}}}, func(_ context.Context, j judge.Job) error { job = j; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.judgeService.ApplyResult(judge.JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: 1, Verdict: "accepted", CaseCount: 1, CaseResults: []judge.CaseResult{{JobID: job.JobID, RunID: job.RunID, CaseID: job.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted"}}}); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/submissions/%s/revisions/%s/cases/%s/previews", v.ID, v.CurrentRevision.ID, job.Tests[0].CaseID)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request := httptest.NewRequest("GET", path, nil).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	s.Router().ServeHTTP(response, request)
	var result struct {
		Data struct {
			Artifacts map[string]caseFilePreview `json:"artifacts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"input", "answer"} {
		preview := result.Data.Artifacts[kind]
		if preview.Status != "ready" || preview.Preview == nil || *preview.Preview != strings.Repeat("x", 1024) || preview.Bytes != 2048 || !preview.Truncated {
			t.Fatalf("%s range preview failed: %+v", kind, preview)
		}
	}
	if ranges.Load() != 2 {
		t.Fatal("unexpected repeated object reads", ranges.Load())
	}
}
