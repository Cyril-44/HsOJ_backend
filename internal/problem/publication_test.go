package problem

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestEditsAndConfigurationStayDraftUntilPublication(t *testing.T) {
	s := NewService()
	owner, reader := uuid.New(), uuid.New()
	created, err := s.CreateProblem(owner, problemInput("publication", "traditional", nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grantProblem(s, owner, created.Slug, GrantInput{Subject: SubjectUser, SubjectID: reader, Permission: PermissionView, Effect: EffectAllow, Reason: "reader"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReaderProblem(reader, created.Slug); err != ErrNotFound {
		t.Fatalf("unpublished problem was readable: %v", err)
	}
	if matches := s.ListProblems(reader); len(matches) != 0 {
		t.Fatal("unpublished problem appeared in the reader's list")
	}
	active, err := publishStatement(s, owner, created.Slug, created.CurrentRevisionID, "initial publication")
	if err != nil {
		t.Fatal(err)
	}
	branches := cloneBranches(active.CurrentRevision.Branches)
	branches[0].Title = "Unpublished title"
	limit := 2000
	config := map[string]any{"checker": map[string]any{"kind": "default"}}
	draft, err := s.UpdateProblem(owner, created.Slug, ProblemUpdate{Branches: &branches, TimeLimitMS: &limit, TypeConfig: &config})
	if err != nil || draft.CurrentRevision.State != StateDraft || draft.CurrentRevision.PublishedAt != nil {
		t.Fatalf("edit became published: %+v %v", draft.CurrentRevision, err)
	}
	metadata, err := s.ProblemMetaUpdateRequest(owner, created.Slug, ProblemMetaUpdate{Languages: &[]ProblemLanguage{}, Tags: &[]string{"unpublished"}, Difficulty: Difficulty(9).Ptr()})
	if err != nil || metadata.CurrentRevision.State != StateDraft || len(metadata.Languages) != 0 {
		t.Fatalf("configuration did not remain a draft: %+v %v", metadata, err)
	}
	view, err := s.ReaderProblem(reader, created.Slug)
	if err != nil || view.CurrentRevisionID != active.CurrentRevisionID || len(view.Languages) != 3 || len(view.Tags) != 0 || view.Difficulty != active.Difficulty || view.CurrentRevision.TimeLimitMS != active.CurrentRevision.TimeLimitMS {
		t.Fatalf("reader received draft state: %+v %v", view, err)
	}
	if len(view.Revisions) != 1 || view.Revisions[0].ID != active.CurrentRevisionID {
		t.Fatalf("draft history exposed to reader: %+v", view.Revisions)
	}
	readerBranches, err := s.Branches(reader, created.Slug)
	if err != nil || readerBranches[0].Title != active.CurrentRevision.Branches[0].Title {
		t.Fatalf("branch read exposed draft content: %+v %v", readerBranches, err)
	}
	if matches := s.ListProblems(reader, ListFilter{Q: "Unpublished title"}); len(matches) != 0 {
		t.Fatal("reader search matched an unpublished title")
	}
	if published, ok := PublishedDetail(metadata); !ok || published.CurrentRevisionID != active.CurrentRevisionID || len(published.Languages) != 3 {
		t.Fatal("judge selection used a draft")
	}
	published, err := publishStatement(s, owner, created.Slug, metadata.CurrentRevisionID, "explicit publication")
	if err != nil || published.CurrentRevision.State != StateActive || len(published.Languages) != 0 {
		t.Fatalf("publication failed: %+v %v", published, err)
	}
	view, err = s.ReaderProblem(reader, created.Slug)
	if err != nil || view.CurrentRevisionID != published.CurrentRevisionID || view.CurrentRevision.Branches[0].Title != branches[0].Title || len(view.Languages) != 0 || len(view.Tags) != 1 || view.Difficulty != 9 {
		t.Fatalf("publication did not expose complete configuration: %+v %v", view, err)
	}
	restored, err := restoreStatement(s, owner, created.Slug, active.CurrentRevisionID, "restore original into draft")
	if err != nil || restored.CurrentRevision.State != StateDraft || restored.CurrentRevision.PublishedAt != nil || len(restored.Languages) != 3 {
		t.Fatalf("restore should append a draft with original metadata: %+v %v", restored, err)
	}
	view, err = s.ReaderProblem(reader, created.Slug)
	if err != nil || view.CurrentRevisionID != published.CurrentRevisionID || len(view.Languages) != 0 {
		t.Fatal("restoring history changed the published version")
	}
}

func TestMetaUpdatedOmittedWhenZero(t *testing.T) {
	s := NewService()
	owner := uuid.New()
	created, err := s.CreateProblem(owner, problemInput("meta-zero", "traditional", nil))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(created)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if strings.Contains(body, `"metaUpdatedBy"`) || strings.Contains(body, `"metaUpdatedAt"`) {
		t.Fatalf("expected unset metaUpdatedBy/metaUpdatedAt to be omitted from JSON, got: %s", body)
	}

	updated, err := s.ProblemMetaUpdateRequest(owner, created.Slug, ProblemMetaUpdate{Tags: &[]string{"dp"}})
	if err != nil {
		t.Fatal(err)
	}
	updatedRaw, err := json.Marshal(updated)
	if err != nil {
		t.Fatal(err)
	}
	updatedBody := string(updatedRaw)
	if !strings.Contains(updatedBody, `"metaUpdatedBy":"`+owner.String()+`"`) {
		t.Fatalf("expected metaUpdatedBy after meta update, got: %s", updatedBody)
	}
	if !strings.Contains(updatedBody, `"metaUpdatedAt":"`) {
		t.Fatalf("expected metaUpdatedAt after meta update, got: %s", updatedBody)
	}
}
