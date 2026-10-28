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
	saved, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevision: view.Version, ProblemUpdate: ProblemUpdate{Reason: "data"}, Testdata: &tests})
	if err != nil {
		t.Fatal(err)
	}
	copied, err := s.Fork(editor, slug, saved.RevisionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if copied.OwnerID != editor || copied.ID == view.ID || copied.PublishedRevisionID != uuid.Nil || copied.CurrentRevision.RevisionNo != 1 || !strings.HasPrefix(copied.CurrentRevision.Reason, "forked from workspace version ") {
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
	if _, err = s.PatchEditor(editor, copied.Slug, EditorPatch{ExpectedRevision: 1, ProblemUpdate: ProblemUpdate{Reason: "independent"}, Testdata: &EditorTestdata{Groups: changed}}); err != nil {
		t.Fatal(err)
	}
	original, _ := s.EditorTestdata(owner, slug)
	if original.Groups[0].Score != 17 {
		t.Fatal("fork edited source")
	}
	if _, err = s.Fork(reader, slug, saved.RevisionID, nil); err != ErrNotFound {
		t.Fatal("reader copied private test data", err)
	}
}
