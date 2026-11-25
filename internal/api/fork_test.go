package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func TestProblemForkCopiesFilesOnceAndRetainsSource(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "fork-owner@example.com")
	reader, readerToken := fixUser(t, s, "fork-reader@example.com")
	created, err := s.problemService.CreateProblem(owner, problem.ProblemInput{Slug: "fork-source", Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Copied"}}, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	file, err := s.storageService.PutNamed(context.Background(), storage.ProblemFile, owner, created.Slug, "one.in", "secret input", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	editor, _ := s.problemService.Editor(owner, created.Slug)
	tests := &problem.EditorTestdata{Groups: []problem.DraftGroup{{Name: "data", Score: 100, ScoringType: "sum", Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{FileID: uuid.MustParse(file.ID)}}}}}}
	saved, err := s.problemService.PatchEditor(owner, created.Slug, problem.EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: problem.ProblemUpdate{Reason: "attach data"}, Testdata: tests})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = grantProblem(s.problemService, owner, created.Slug, problem.GrantInput{Subject: problem.SubjectUser, SubjectID: reader, Permission: problem.PermissionView, Effect: problem.EffectAllow, Reason: "view"}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"", "bad/slug", "a", strings.Repeat("x", 129)} {
		response := doJSON(t, s, "POST", "/problems/fork-source/fork", token, fmt.Sprintf(`{"revisionId":%q,"slug":%q}`, saved.RevisionID, target))
		if response.Code != 400 {
			t.Fatal("invalid target accepted", target, response.Code)
		}
	}
	body := fmt.Sprintf(`{"revisionId":%q,"slug":"fork-copy"}`, saved.RevisionID)
	denied := doJSON(t, s, "POST", "/problems/fork-source/fork", readerToken, body)
	if denied.Code != 404 {
		t.Fatal("reader forked private data", denied.Code, denied.Body.String())
	}
	response := doJSON(t, s, "POST", "/problems/fork-source/fork", token, body)
	if response.Code != 201 {
		t.Fatal(response.Code, response.Body.String())
	}
	var envelope struct {
		Data problem.ProblemDetail `json:"data"`
	}
	json.Unmarshal(response.Body.Bytes(), &envelope)
	fork := envelope.Data
	if fork.Slug != "fork-copy" {
		t.Fatal("custom slug was not retained")
	}
	if duplicate := doJSON(t, s, "POST", "/problems/fork-source/fork", token, body); duplicate.Code != 409 {
		t.Fatal("duplicate target accepted", duplicate.Code)
	}
	data, err := s.problemService.EditorTestdata(owner, fork.Slug)
	if err != nil {
		t.Fatal(err)
	}
	id := data.Groups[0].Cases[0].Input.FileID
	if id.String() == file.ID || id == uuid.Nil {
		t.Fatal("file binding was shared")
	}
	record, err := s.storageService.Record(id.String())
	if err != nil || record.ProblemSlug != fork.Slug {
		t.Fatal("file bound to wrong problem", err)
	}
	content, err := s.storageService.Get(context.Background(), id.String())
	if err != nil || content != "secret input" {
		t.Fatal("copied bytes differ", err)
	}
	history, _ := s.problemService.History(owner, fork.Slug, "", 1, 20)
	if len(history.Items) != 1 {
		t.Fatal("fork has extra history")
	}
	files, err := s.storageService.ProblemFilesAt(context.Background(), fork.Slug, fork.CurrentRevision.FileManifestID)
	if err != nil || len(files) != 1 || files[0].ID != id.String() {
		t.Fatal("manifest/data UUIDs disagree", err)
	}
}

func TestCollaboratorForkWithOwnerPDFAttachment(t *testing.T) {
	s := fixServer(t)
	owner, _ := fixUser(t, s, "pdf-owner@example.com")
	collaborator, collabToken := fixUser(t, s, "pdf-collab@example.com")

	created, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		Slug:          "pdf-source",
		Branches:      []problem.LocalizedContent{{Branch: "Default", Title: "PDF Source"}},
		TypeCode:      "traditional",
		TimeLimitMS:   1000,
		MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	pdfRecord, err := s.storageService.PutStatementAttachment(context.Background(), owner, created.Slug, "statement.pdf", "%PDF-1.4\n%%EOF\n", "application/pdf")
	if err != nil {
		t.Fatal(err)
	}
	pdfID := uuid.MustParse(pdfRecord.ID)

	editor, err := s.problemService.Editor(owner, created.Slug)
	if err != nil {
		t.Fatal(err)
	}
	branches := problem.Revision{Branches: editor.CurrentRevision.Branches}.Branches
	branches[0].StatementMode = "pdf"
	branches[0].Statement = ""
	branches[0].InputSpec = ""
	branches[0].OutputSpec = ""
	branches[0].Samples = nil
	branches[0].PDFFileID = &pdfID
	saved, err := s.problemService.PatchEditor(owner, created.Slug, problem.EditorPatch{
		ExpectedRevisions: editor.SectionVersions,
		ProblemUpdate:     problem.ProblemUpdate{Reason: "attach pdf", Branches: &branches},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grantProblem(s.problemService, owner, created.Slug, problem.GrantInput{
		Subject: problem.SubjectUser, SubjectID: collaborator, Permission: problem.PermissionEdit, Effect: problem.EffectAllow, Reason: "collaborator",
	}); err != nil {
		t.Fatal(err)
	}

	response := doJSON(t, s, "POST", "/problems/pdf-source/fork", collabToken, fmt.Sprintf(`{"revisionId":%q,"slug":"pdf-collab-copy"}`, saved.RevisionID))
	if response.Code != 201 {
		t.Fatalf("collaborator fork with owner PDF expected 201, got %d: %s", response.Code, response.Body.String())
	}

	// Forked problem has an authorized attachment binding so the collaborator can download the PDF from the fork.
	download := doJSON(t, s, "GET", "/problems/pdf-collab-copy/editor/attachments/"+pdfRecord.ID, collabToken, "")
	if download.Code != 200 || !strings.HasPrefix(download.Body.String(), "%PDF-1.4") {
		t.Fatalf("expected 200 PDF download on forked problem, got %d: %s", download.Code, download.Body.String())
	}
}

func TestTemporaryForkCopiesFilesConcurrentlyWithBoundedPreviews(t *testing.T) {
	var copying atomic.Bool
	var active, peak, copies, previews atomic.Int32
	started := make(chan struct{})
	payload := strings.Repeat("x", 2048)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
			return
		}
		if r.Method == "HEAD" {
			return
		}
		if r.Method == "PUT" {
			if r.Header.Get("X-Amz-Copy-Source") != "" {
				copies.Add(1)
				fmt.Fprint(w, `<CopyObjectResult><LastModified>2026-10-01T00:00:00.000Z</LastModified><ETag>"fixture"</ETag></CopyObjectResult>`)
			} else {
				io.Copy(io.Discard, r.Body)
				w.Header().Set("ETag", `"fixture"`)
			}
			return
		}
		if r.Method != "GET" || r.Header.Get("Range") != "bytes=0-1027" {
			t.Error("unexpected full-object read", r.Method, r.Header.Get("Range"))
			w.WriteHeader(400)
			return
		}
		if copying.Load() {
			previews.Add(1)
			n := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
			}
			if n == 2 && peak.Load() == 2 {
				select {
				case <-started:
				default:
					close(started)
				}
			}
			select {
			case <-started:
			case <-r.Context().Done():
				return
			}
		}
		http.ServeContent(w, r, "data", time.Unix(1, 0), strings.NewReader(payload))
	}))
	defer provider.Close()
	s := fixServer(t)
	owner, token := fixUser(t, s, "parallel-temporary-fork@example.test")
	objects, err := storage.New(strings.TrimPrefix(provider.URL, "http://"), "fixture", "fixture", "fixture", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.storageService = objects
	s.judgeService.SetObjectStore(objectStoreAdapter{service: objects})
	files := []judge.TemporaryFile{}
	for i := range 10 {
		for _, ext := range []string{"in", "out"} {
			name := fmt.Sprintf("case%02d.%s", i, ext)
			file, err := objects.PutNamed(t.Context(), storage.UserData, owner, "", name, payload, "text/plain")
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, judge.TemporaryFile{Name: name, FileID: uuid.MustParse(file.ID)})
		}
	}
	submitted, err := s.judgeService.Create(t.Context(), judge.SubmissionInput{Actor: owner, Language: "cpp/17", Temporary: &judge.TemporaryInput{TypeCode: "traditional", Source: "int main(){}", Files: files}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	copying.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	request := httptest.NewRequestWithContext(ctx, "POST", "/submissions/"+submitted.ID.String()+"/fork", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	s.Router().ServeHTTP(response, request)
	if response.Code != 200 {
		t.Fatal("parallel fork failed", response.Code, response.Body.String())
	}
	if peak.Load() < 2 || peak.Load() > 6 || copies.Load() != 20 || previews.Load() != 20 {
		t.Fatal("serial/unbounded/redundant object work", peak.Load(), copies.Load(), previews.Load())
	}
	var result struct {
		Data struct{ Files []temporaryUploadedFile }
	}
	if err = json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Files) != 20 {
		t.Fatal("missing copied files")
	}
	for i, file := range result.Data.Files {
		if file.Name != files[i].Name || file.FileID == files[i].FileID.String() || len(file.Preview) != 1024 || !file.Truncated {
			t.Fatal("file order, independent UUID or preview changed", i, file.Name)
		}
	}
}

func TestTemporaryForkCopiesOnlyDataAndConfig(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "temporary-fork-owner@example.com")
	otherID, other := fixUser(t, s, "temporary-fork-other@example.com")
	files := temporaryUpload(t, s, token, map[string]string{"main.py": "print(2)", "one.in": strings.Repeat("1", 2048), "one.out": "2", "checker.cpp": "int main(){}"}, "")
	input := judge.TemporaryInput{TypeCode: "traditional", TimeLimitMS: 3000, MemoryLimitKB: 65536, Files: files}
	for _, file := range files {
		if file.Name == "main.py" {
			input.SourceFileID = file.FileID
		}
	}
	submitted, err := s.judgeService.Create(context.Background(), judge.SubmissionInput{Actor: owner, Language: "python/3", Temporary: &input}, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := "/submissions/" + submitted.ID.String() + "/fork"
	if response := doJSON(t, s, "GET", "/submissions/"+submitted.ID.String(), other, ""); response.Code != 403 {
		t.Fatal("temporary result/source must remain private", response.Code)
	}
	if response := doJSON(t, s, "POST", path, "", `{}`); response.Code != 401 {
		t.Fatal("anonymous fork allowed", response.Code)
	}
	response := doJSON(t, s, "POST", path, other, `{}`)
	if response.Code != 200 {
		t.Fatal(response.Code, response.Body.String())
	}
	var result struct {
		Data struct {
			TypeCode, Language string
			TimeLimitMS        int `json:"timeLimitMs"`
			Files              []temporaryUploadedFile
		} `json:"data"`
	}
	json.Unmarshal(response.Body.Bytes(), &result)
	if result.Data.TimeLimitMS != 3000 || result.Data.Language != "python/3" || len(result.Data.Files) != 3 {
		t.Fatal("missing configuration/data", response.Body.String())
	}
	for _, copied := range result.Data.Files {
		if copied.Name == "main.py" || len(copied.Preview) > 1024 {
			t.Fatal("source or excessive preview copied")
		}
		for _, original := range files {
			if copied.FileID == original.FileID.String() {
				t.Fatal("fork shares mutable ownership binding")
			}
		}
		record, _ := s.storageService.Record(copied.FileID)
		if record.OwnerID != otherID || record.Category != storage.UserData {
			t.Fatal("fork file is not private")
		}
	}
}
