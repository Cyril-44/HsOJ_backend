package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

func TestProblemPublishedQuerySelectsPublishedSnapshotForEditors(t *testing.T) {
	s := fixServer(t)
	ownerID, token := fixUser(t, s, "published-view@hsoj.local")
	const slug = "published-view"
	mustCreateProblem(t, s, ownerID, slug, uuid.Nil, true, false)

	editor, err := s.problemService.Editor(ownerID, slug)
	if err != nil {
		t.Fatal(err)
	}
	languages := []problem.ProblemLanguage{{Language: "go"}}
	updated, err := s.problemService.PatchEditor(ownerID, slug, problem.EditorPatch{
		ExpectedRevisions: editor.SectionVersions,
		ProblemUpdate:     problem.ProblemUpdate{TimeLimitMS: intPointer(321)},
		Metadata:          &problem.ProblemMetaUpdate{Languages: &languages},
	})
	if err != nil {
		t.Fatal(err)
	}

	read := func(path string) problem.ProblemDetail {
		t.Helper()
		response := doJSON(t, s, http.MethodGet, path, token, "")
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", path, response.Code, response.Body.String())
		}
		var envelope struct {
			Data problem.ProblemDetail `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Data
	}

	defaultView := read("/problems/" + slug)
	publishedView := read("/problems/" + slug + "?published=true")
	if defaultView.CurrentRevision.ID != updated.RevisionID || defaultView.CurrentRevision.TimeLimitMS != 321 {
		t.Fatalf("default view did not retain editor draft: %+v", defaultView.CurrentRevision)
	}
	if publishedView.CurrentRevision.ID == updated.RevisionID || publishedView.CurrentRevision.TimeLimitMS != 1000 {
		t.Fatalf("published view did not select published snapshot: %+v", publishedView.CurrentRevision)
	}
	if len(defaultView.Languages) != 1 || defaultView.Languages[0].Language != "go" {
		t.Fatalf("default view languages = %+v", defaultView.Languages)
	}
	if len(publishedView.Languages) != len(problem.DefaultProblemLanguages())+1 {
		t.Fatalf("published view languages = %+v", publishedView.Languages)
	}
	for _, language := range publishedView.Languages {
		if language.Language == "go" {
			t.Fatalf("published view unexpectedly contains draft language metadata: %+v", publishedView.Languages)
		}
	}
}

func intPointer(value int) *int { return &value }
