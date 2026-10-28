package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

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
	saved, err := s.problemService.PatchEditor(owner, created.Slug, problem.EditorPatch{ExpectedRevision: editor.Version, ProblemUpdate: problem.ProblemUpdate{Reason: "attach data"}, Testdata: tests})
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

func TestTemporaryForkCopiesOnlyDataAndConfig(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "temporary-fork-owner@example.com")
	_, other := fixUser(t, s, "temporary-fork-other@example.com")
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
	if response := doJSON(t, s, "POST", path, other, `{}`); response.Code != 403 {
		t.Fatal("foreign temporary data copied", response.Code)
	}
	response := doJSON(t, s, "POST", path, token, `{}`)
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
		if record.OwnerID != owner || record.Category != storage.UserData {
			t.Fatal("fork file is not private")
		}
	}
}
