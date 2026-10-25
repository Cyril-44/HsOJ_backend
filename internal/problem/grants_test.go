package problem

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

type grantIdentities struct{ admin, member, team uuid.UUID }

func (d grantIdentities) IsAdmin(id uuid.UUID) bool { return id == d.admin }
func (d grantIdentities) TeamIDsForUser(id uuid.UUID) []uuid.UUID {
	if id == d.member {
		return []uuid.UUID{d.team}
	}
	return nil
}

func TestBatchGrantsAuthorizationAndAtomicity(t *testing.T) {
	owner, editor, team, admin := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	s := NewService(grantIdentities{admin, editor, team})
	p, err := s.CreateProblem(owner, ProblemInput{Slug: "batch-grants", TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "en", Title: "Batch grants"}}, Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	input := BatchGrantInput{Subjects: []GrantSubject{{SubjectUser, uuid.New()}, {SubjectTeam, team}}, Permissions: []Permission{PermissionView, PermissionEdit}, Effect: "allow", Reason: "assign personal and team editing"}
	grants, err := s.BatchGrants(owner, p.Slug, input)
	if err != nil || len(grants) != 4 {
		t.Fatalf("batch=%+v err=%v", grants, err)
	}
	detail, err := s.ReaderProblem(editor, p.Slug)
	if err != nil || detail.Permissions == nil || !detail.Permissions.Edit || detail.Permissions.AssignPermissions {
		t.Fatalf("team capability=%+v err=%v", detail.Permissions, err)
	}
	limit := 1500
	updated, err := s.UpdateProblem(editor, p.Slug, ProblemUpdate{TimeLimitMS: &limit, Reason: "team editor saves changes"})
	if err != nil || updated.Permissions == nil || !updated.Permissions.Edit || updated.Permissions.AssignPermissions {
		t.Fatalf("write response lost team capabilities: %+v err=%v", updated.Permissions, err)
	}
	if _, err := s.BatchGrants(editor, p.Slug, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("editor assigned grants: %v", err)
	}
	if _, err := s.CreateGrant(editor, p.Slug, GrantInput{Subject: SubjectUser, SubjectID: uuid.New(), Permission: PermissionView, Effect: EffectAllow, Reason: "unauthorized"}); err == nil {
		t.Fatal("legacy endpoint allowed editor to assign grants")
	}
	// Even a historical manage grant cannot delegate the author's authority.
	s.problems[p.ID].grants = append(s.problems[p.ID].grants, Grant{ID: uuid.New(), ProblemID: p.ID, Subject: SubjectUser, SubjectID: editor, Permission: PermissionManage, Effect: EffectAllow})
	if s.Can(editor, p.Slug, PermissionManage) {
		t.Fatal("historical manage grant delegated author authority")
	}
	before, _ := s.Grants(owner, p.Slug)
	bad := input
	bad.Subjects = append(append([]GrantSubject{}, input.Subjects...), GrantSubject{SubjectUser, uuid.Nil})
	if _, err := s.BatchGrants(owner, p.Slug, bad); err == nil {
		t.Fatal("invalid batch accepted")
	}
	after, _ := s.Grants(owner, p.Slug)
	if len(after) != len(before) {
		t.Fatal("invalid batch partially changed grants")
	}
	for i := range before {
		if before[i].ID != after[i].ID {
			t.Fatal("invalid batch replaced valid rows")
		}
	}
	expiry := time.Now().Add(-time.Hour)
	bad = input
	bad.ExpiresAt = &expiry
	if _, err := s.BatchGrants(owner, p.Slug, bad); err == nil {
		t.Fatal("expired assignment accepted")
	}
	bad = input
	bad.Permissions = []Permission{PermissionManage}
	if _, err := s.BatchGrants(owner, p.Slug, bad); err == nil {
		t.Fatal("manage authority can be assigned")
	}
	// Explicit deny wins over the team edit grant; only the selected override changes.
	_, err = s.BatchGrants(admin, p.Slug, BatchGrantInput{Subjects: []GrantSubject{{SubjectUser, editor}}, Permissions: []Permission{PermissionEdit}, Effect: "deny", Reason: "temporarily suspend edit"})
	if err != nil || s.Can(editor, p.Slug, PermissionEdit) {
		t.Fatalf("deny ignored: %v", err)
	}
	_, err = s.BatchGrants(owner, p.Slug, BatchGrantInput{Subjects: []GrantSubject{{SubjectUser, editor}}, Permissions: []Permission{PermissionEdit}, Effect: "inherit", Reason: "restore inherited access"})
	if err != nil || !s.Can(editor, p.Slug, PermissionEdit) {
		t.Fatalf("inherit failed: %v", err)
	}
	before, _ = s.Grants(owner, p.Slug)
	_, err = s.BatchGrants(owner, p.Slug, BatchGrantInput{RevokeIDs: []uuid.UUID{before[0].ID, uuid.New()}, Reason: "invalid revocation"})
	if err == nil {
		t.Fatal("unknown grant accepted")
	}
	after, _ = s.Grants(owner, p.Slug)
	if len(after) != len(before) {
		t.Fatal("revocation partially committed")
	}
	after, err = s.BatchGrants(owner, p.Slug, BatchGrantInput{RevokeIDs: []uuid.UUID{before[0].ID, before[1].ID}, Reason: "revoke selected grants"})
	if err != nil || len(after) != len(before)-2 {
		t.Fatalf("revoke=%+v err=%v", after, err)
	}
}

func TestInteractionSettingSurvivesDraftAndPublication(t *testing.T) {
	s := NewService()
	owner := uuid.New()
	p, err := s.CreateProblem(owner, ProblemInput{Slug: "recording-draft", TypeCode: "interactive", TypeConfig: map[string]any{"interactor": map[string]any{"text": "int main() {}"}}, Branches: []LocalizedContent{{Branch: "en", Title: "Record"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	input := DraftInput{TypeCode: "interactive", Groups: []DraftGroup{{Name: "all", Score: 100, ScoringType: "sum", Cases: []DraftCase{{Type: "interactive", Config: map[string]any{"recordInteraction": false}}}}}, Reason: "configure recording"}
	saved, err := s.SaveTestdataDraft(owner, p.Slug, input)
	if err != nil || saved.Groups[0].Cases[0].Config["recordInteraction"] != false {
		t.Fatalf("draft=%+v err=%v", saved, err)
	}
	saved.Groups[0].Cases[0].Config["recordInteraction"] = true
	read, err := s.TestdataDraft(owner, p.Slug)
	if err != nil || read.Groups[0].Cases[0].Config["recordInteraction"] != false {
		t.Fatal("response mutation rewrote immutable draft")
	}
	input.ExpectedVersion = 1
	published, err := s.PublishTestdataDraft(owner, p.Slug, input)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := s.TestDataRevision(owner, p.Slug, published.PublishedRevisionID.String())
	if err != nil || revision.Groups[0].Cases[0].Config["recordInteraction"] != false {
		t.Fatalf("published=%+v err=%v", revision, err)
	}
	input.ExpectedVersion = 2
	input.Groups[0].Cases[0].Config["recordInteraction"] = "false"
	if _, err := s.SaveTestdataDraft(owner, p.Slug, input); err == nil {
		t.Fatal("non-boolean recording setting accepted")
	}
}
