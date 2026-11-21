package problem

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestProblemForkHasOnePrivateIndependentSnapshot(t *testing.T) {
	s, identities, owner, reader, slug := workspaceFixture(t)
	editor := uuid.New()
	if _, err := grantProblem(s, owner, slug, GrantInput{Subject: SubjectUser, SubjectID: editor, Permission: PermissionEdit, Effect: EffectAllow, Reason: "collaboration"}); err != nil {
		t.Fatal(err)
	}
	view, _ := s.Editor(owner, slug)
	tests := EditorTestdata{Groups: []DraftGroup{{Name: "all", Ordinal: 1, Score: 17, ScoringType: "sum", Cases: []DraftCase{{Type: "traditional", Input: Asset{Text: "1"}, ExpectedOutput: Asset{Text: "2"}}}}}}
	saved, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevisions: view.SectionVersions, ProblemUpdate: ProblemUpdate{Reason: "data"}, Testdata: &tests})
	if err != nil {
		t.Fatal(err)
	}
	copied, err := s.Fork(editor, slug, "workspace-copy", saved.RevisionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if copied.Slug != "workspace-copy" || copied.OwnerID != editor || copied.ID == view.ID || copied.PublishedRevisionID != uuid.Nil || copied.CurrentRevision.RevisionNo != 1 || !strings.HasPrefix(copied.CurrentRevision.Reason, "forked from workspace version ") {
		t.Fatalf("incorrect fork: %+v", copied)
	}
	if len(copied.Grants) != 0 || s.Can(reader, copied.Slug, PermissionView) || s.Can(owner, copied.Slug, PermissionView) {
		t.Fatal("fork inherited source permissions")
	}
	if !s.Can(identities.admin, copied.Slug, PermissionEdit) {
		t.Fatal("admin lost normal access")
	}
	history, err := s.History(editor, copied.Slug, "", 1, 20)
	if err != nil || len(history.Items) != 1 {
		t.Fatal("source history was copied", err)
	}
	data, err := s.EditorTestdata(editor, copied.Slug)
	if err != nil || data.Groups[0].Score != 17 || data.Groups[0].Cases[0].Input.Text != "1" {
		t.Fatal("testdata missing", err)
	}
	changed := cloneDraftGroups(data.Groups)
	changed[0].Score = 99
	copyEditor, _ := s.Editor(editor, copied.Slug)
	if _, err = s.PatchEditor(editor, copied.Slug, EditorPatch{ExpectedRevisions: copyEditor.SectionVersions, ProblemUpdate: ProblemUpdate{Reason: "independent"}, Testdata: &EditorTestdata{Groups: changed}}); err != nil {
		t.Fatal(err)
	}
	original, _ := s.EditorTestdata(owner, slug)
	if original.Groups[0].Score != 17 {
		t.Fatal("fork edited source")
	}
	if _, err = s.Fork(reader, slug, "reader-copy", saved.RevisionID, nil); err != ErrNotFound {
		t.Fatal("reader copied private test data", err)
	}
}

func TestForkRejectsInvalidOrExistingSlugBeforeCopying(t *testing.T) {
	s, _, owner, _, slug := workspaceFixture(t)
	view, _ := s.Editor(owner, slug)
	calls := 0
	copyFiles := func(*HistoryDetail, string, string) (FinishFork, error) { calls++; return nil, nil }
	for _, target := range []string{"", "a", "bad/slug", strings.Repeat("x", 129)} {
		if _, err := s.Fork(owner, slug, target, view.CurrentRevision.ID, copyFiles); err != ErrInvalidInput {
			t.Fatal("invalid target", target, err)
		}
	}
	for _, target := range []string{slug, strings.ToUpper(slug)} {
		if _, err := s.Fork(owner, slug, target, view.CurrentRevision.ID, copyFiles); err != ErrSlugExists {
			t.Fatal("existing target", err)
		}
	}
	if err := s.DeleteProblem(owner, slug, "retract fixture"); err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateProblem(owner, ProblemInput{Slug: "other-source", TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Other"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Fork(owner, other.Slug, slug, other.CurrentRevision.ID, copyFiles); err != ErrSlugExists {
		t.Fatal("retracted slug reused", err)
	}
	if calls != 0 {
		t.Fatal("invalid/existing target copied files")
	}
}
