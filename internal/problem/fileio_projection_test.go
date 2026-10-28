package problem

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestReadersSeePublishedFileIONamesWithoutJudgeSources(t *testing.T) {
	service := NewService()
	owner, reader := uuid.New(), uuid.New()
	config := map[string]any{"fileIO": map[string]any{"input": "task.in", "output": "task.out"}, "checker": map[string]any{"kind": "testlib", "source": map[string]any{"text": "PRIVATE-CHECKER"}}}
	created, err := service.CreateProblem(owner, problemInput("fileio-info", "traditional", config))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = publishStatement(service, owner, created.Slug, created.CurrentRevisionID, "publish file IO"); err != nil {
		t.Fatal(err)
	}
	if _, err = grantProblem(service, owner, created.Slug, GrantInput{Subject: SubjectUser, SubjectID: reader, Permission: PermissionView, Effect: EffectAllow, Reason: "reader"}); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		detail, err := service.ReaderProblem(reader, created.Slug)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(detail.CurrentRevision.TypeConfig)
		if err != nil {
			t.Fatal(err)
		}
		fileIO, ok := detail.CurrentRevision.TypeConfig["fileIO"].(map[string]any)
		if !ok || fileIO["input"] != want || fileIO["output"] != "task.out" || len(fileIO) != 2 || strings.Contains(string(raw), "PRIVATE-CHECKER") || strings.Contains(string(raw), "fileId") {
			t.Fatalf("unsafe or missing reader projection: %s", raw)
		}
	}
	check("task.in")
	config["fileIO"] = map[string]any{"input": "draft.in", "output": "task.out"}
	draft, err := service.UpdateProblem(owner, created.Slug, ProblemUpdate{TypeConfig: &config})
	if err != nil {
		t.Fatal(err)
	}
	check("task.in")
	if _, err = publishStatement(service, owner, created.Slug, draft.CurrentRevisionID, "publish changed file IO"); err != nil {
		t.Fatal(err)
	}
	check("draft.in")
	if projected := ProjectSubmissionConfig(nil); projected.FileIO != nil {
		t.Fatal("ordinary stdin/stdout gained file IO")
	}
}
