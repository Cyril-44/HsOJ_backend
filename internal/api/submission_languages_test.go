package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"hsoj/internal/problem"
)

func TestNewProblemLanguageDefaults(t *testing.T) {
	s := fixServer(t)
	_, token := fixUser(t, s, "language-defaults@hsoj.local")
	for _, tc := range []struct {
		name, field string
		refs        []string
	}{
		{"default", "", []string{"cpp/14", "cpp/17", "cpp/20"}},
		{"disabled", `,"languages":[]`, []string{}},
		{"custom", `,"languages":[{"language":"go","version":""}]`, []string{"go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"slug":"languages-%s","branches":[{"branch":"Default","title":"Language defaults"}],"typeCode":"traditional","timeLimitMs":1000,"memoryLimitKb":262144%s}`, tc.name, tc.field)
			record := doJSON(t, s, http.MethodPost, "/problems", token, body)
			if record.Code != http.StatusCreated {
				t.Fatalf("create: %d %s", record.Code, record.Body.String())
			}
			var response struct{ Data problem.ProblemDetail }
			if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if len(response.Data.Languages) != len(tc.refs) {
				t.Fatalf("languages: %+v", response.Data.Languages)
			}
			for index, ref := range tc.refs {
				if response.Data.Languages[index].Ref() != ref {
					t.Fatalf("language %d: %+v want %s", index, response.Data.Languages[index], ref)
				}
			}
		})
	}
}

func TestSubmissionRequiresEnabledLanguagesAndPublishedTestdata(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "language-gate@hsoj.local")
	created, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		Slug: "language-gate", TypeCode: "traditional", Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}},
		Branches:    []problem.LocalizedContent{{Branch: "Default", Title: "Submission gates"}},
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, owner, created.Slug, created.CurrentRevision.ID, "publish fixture"); err != nil {
		t.Fatal(err)
	}
	assertError := func(path, body, want string) {
		t.Helper()
		record := doJSON(t, s, http.MethodPost, path, token, body)
		var response struct{ Error struct{ Code string } }
		if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if record.Code != http.StatusBadRequest || response.Error.Code != want {
			t.Fatalf("%s: %d %s; want %s", path, record.Code, record.Body.String(), want)
		}
	}
	submitBody := func(ref string) string {
		return fmt.Sprintf(`{"problemSlug":"language-gate","language":%q,"source":"int main(){}"}`, ref)
	}
	assertError("/submissions", submitBody("python/3"), "unsupported_language")
	assertError("/submissions", submitBody("cpp/17"), "testdata_unpublished")
	draft := datasetInput{
		TypeCode: "traditional", Reason: "save draft fixture",
		Groups: []problem.DraftGroup{{Name: "all", Score: 100, ScoringType: "sum", Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}}}},
	}
	saved, err := saveDatasetDraft(s.problemService, owner, created.Slug, draft)
	if err != nil {
		t.Fatal(err)
	}
	assertError("/submissions", submitBody("cpp/17"), "testdata_unpublished")
	draft.ExpectedVersion = saved.Version
	if _, err := publishDataset(s.problemService, owner, created.Slug, draft); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"cpp/14", "cpp/17", "cpp/20"} {
		record := doJSON(t, s, http.MethodPost, "/submissions", token, submitBody(ref))
		if record.Code != http.StatusAccepted {
			t.Fatalf("enabled %s: %d %s", ref, record.Code, record.Body.String())
		}
	}
	cleared := patchEditorJSON(t, s, "language-gate", token, `{"metadata":{"languages":[]}}`)
	if cleared.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", cleared.Code, cleared.Body.String())
	}
	var response struct{ Data problem.ProblemDetail }
	if err := json.Unmarshal(cleared.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	view, err := s.problemService.Problem(owner, created.Slug)
	if published, ok := problem.PublishedDetail(view); err != nil || !ok || len(published.Languages) == 0 {
		t.Fatalf("draft disabled published languages: %v", err)
	}
	if _, err := publishStatement(s.problemService, owner, created.Slug, response.Data.CurrentRevisionID, "publish disabled languages"); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"cpp/14", "cpp/17", "cpp/20", "python/3", "go"} {
		assertError("/submissions", submitBody(ref), "unsupported_language")
		assertError("/problems/language-gate/ide/run", fmt.Sprintf(`{"language":%q,"source":"int main(){}","input":""}`, ref), "unsupported_language")
	}
}
