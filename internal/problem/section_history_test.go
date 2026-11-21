package problem

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestIndependentSectionVersionsHistoryAndRestore(t *testing.T) {
	s, _, owner, reader, slug := workspaceFixture(t)
	initial, err := s.Editor(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	if initial.SectionVersions.Statement != 1 || initial.SectionVersions.Config != 1 || initial.SectionVersions.Testdata != 1 {
		t.Fatalf("initial section versions = %+v", initial.SectionVersions)
	}
	emptyTags := []string{}
	noOp, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevisions: initial.SectionVersions, ProblemUpdate: ProblemUpdate{Reason: "no-op config save"}, Metadata: &ProblemMetaUpdate{Tags: &emptyTags}})
	if err != nil || noOp.SectionVersions != initial.SectionVersions || noOp.Version != initial.Version {
		t.Fatalf("no-op metadata save added history: %+v %v", noOp, err)
	}
	limit := initial.CurrentRevision.TimeLimitMS + 100
	configSave, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevisions: initial.SectionVersions, ProblemUpdate: ProblemUpdate{TimeLimitMS: &limit, Reason: "update judge time"}})
	if err != nil {
		t.Fatal(err)
	}
	if configSave.SectionVersions.Config != initial.SectionVersions.Config+1 || configSave.SectionVersions.Statement != initial.SectionVersions.Statement {
		t.Fatalf("config edit changed wrong section versions: %+v", configSave.SectionVersions)
	}
	branches := []LocalizedContent{{Branch: "Default", Title: "Independent statement", Statement: "new"}}
	statementSave, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevisions: SectionVersions{Statement: initial.SectionVersions.Statement}, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: "update statement"}})
	if err != nil {
		t.Fatalf("unrelated config version should not conflict: %v", err)
	}
	if statementSave.SectionVersions.Config != configSave.SectionVersions.Config || statementSave.SectionVersions.Statement != configSave.SectionVersions.Statement+1 {
		t.Fatalf("statement edit changed wrong section versions: %+v", statementSave.SectionVersions)
	}
	page, err := s.SectionHistory(owner, slug, "statement", 1, 20)
	if err != nil || page.Total != 2 {
		t.Fatalf("statement history total=%d err=%v", page.Total, err)
	}
	var original SectionRevision
	for _, item := range page.Items {
		if item.Version == 1 {
			original = item
		}
	}
	if original.ID == uuid.Nil {
		t.Fatal("initial statement revision is missing")
	}
	var snapshot struct {
		Branches []LocalizedContent `json:"branches"`
	}
	if err := json.Unmarshal(original.Data, &snapshot); err != nil || len(snapshot.Branches) != 1 || snapshot.Branches[0].Title != "Original" {
		t.Fatalf("bad statement snapshot: %+v %v", snapshot, err)
	}
	restored, err := s.RestoreSection(owner, slug, "statement", original.ID, statementSave.SectionVersions.Statement, "restore original statement")
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.Editor(owner, slug)
	if err != nil || view.CurrentRevision.Branches[0].Title != "Original" || view.CurrentRevision.TimeLimitMS != limit {
		t.Fatalf("section restore did not preserve config: %+v %v", view, err)
	}
	if restored.SectionVersions.Statement != statementSave.SectionVersions.Statement+1 || restored.SectionVersions.Config != configSave.SectionVersions.Config {
		t.Fatalf("restore versions=%+v", restored.SectionVersions)
	}
	if _, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevisions: SectionVersions{Statement: statementSave.SectionVersions.Statement}, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: "stale statement"}}); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale section patch error=%v", err)
	}
	current, err := s.Editor(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	newLimit := current.CurrentRevision.TimeLimitMS + 50
	groups := []DraftGroup{{Name: "tests", ScoringType: "sum", Score: 100, Cases: []DraftCase{{Type: "traditional", Input: Asset{Text: "1"}, ExpectedOutput: Asset{Text: "2"}}}}}
	combined, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevisions: current.SectionVersions, ProblemUpdate: ProblemUpdate{TimeLimitMS: &newLimit, Reason: "change config and tests together"}, Testdata: &EditorTestdata{Groups: groups}})
	if err != nil {
		t.Fatalf("simultaneous config/testdata patch: %v", err)
	}
	if combined.SectionVersions.Config != current.SectionVersions.Config+1 || combined.SectionVersions.Testdata != current.SectionVersions.Testdata+1 || combined.SectionVersions.Statement != current.SectionVersions.Statement {
		t.Fatalf("combined patch versions=%+v", combined.SectionVersions)
	}
	aclBefore, err := s.Editor(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.BatchGrants(owner, slug, BatchGrantInput{ExpectedRevision: aclBefore.SectionVersions.ACL, Subjects: []GrantSubject{{Kind: SubjectUser, ID: reader}}, Permissions: []Permission{PermissionView}, Effect: "allow", Reason: "grant problem view"}); err != nil {
		t.Fatal(err)
	}
	aclAfter, err := s.Editor(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	if aclAfter.SectionVersions.ACL != aclBefore.SectionVersions.ACL+1 || aclAfter.SectionVersions.Statement != aclBefore.SectionVersions.Statement || aclAfter.SectionVersions.Config != aclBefore.SectionVersions.Config || aclAfter.SectionVersions.Testdata != aclBefore.SectionVersions.Testdata {
		t.Fatalf("ACL edit changed unrelated versions: %+v", aclAfter.SectionVersions)
	}
	aclHistory, err := s.SectionHistory(owner, slug, "acl", 1, 20)
	if err != nil || aclHistory.Total != 1 {
		t.Fatalf("ACL history total=%d err=%v", aclHistory.Total, err)
	}
	if _, err := s.SectionHistory(reader, slug, "acl", 1, 20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-manager accessed ACL history: %v", err)
	}
}
