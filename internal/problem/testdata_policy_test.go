package problem

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestProblemTestdataDownloadPolicySharesACLVersionAndPermissions(t *testing.T) {
	owner, reader, stranger := uuid.New(), uuid.New(), uuid.New()
	s := NewService()
	p, err := s.CreateProblem(owner, ProblemInput{Slug: "testdata-policy", TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Policy"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if s.CanDownloadSubmissionTestdata(reader, p.Slug) {
		t.Fatal("download policy must default off")
	}
	acl, err := s.ACL(owner, p.Slug)
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.BatchGrants(owner, p.Slug, BatchGrantInput{ExpectedRevision: acl.RevisionNo, Subjects: []GrantSubject{{Kind: SubjectUser, ID: reader}}, Permissions: []Permission{PermissionView}, Effect: "allow", Reason: "grant problem view"})
	if err != nil || len(view) != 1 {
		t.Fatalf("grant view: %v", err)
	}
	acl, _ = s.ACL(owner, p.Slug)
	if s.CanDownloadSubmissionTestdata(reader, p.Slug) {
		t.Fatal("view alone must not enable testcase downloads")
	}
	first := acl
	enabled, err := s.SetTestdataDownloadsEnabled(owner, p.Slug, acl.RevisionNo, true, "allow submission testcase downloads")
	if err != nil || !enabled.TestdataDownloadsEnabled {
		t.Fatalf("enable policy: %+v %v", enabled, err)
	}
	if _, err = s.SetTestdataDownloadsEnabled(owner, p.Slug, acl.RevisionNo, false, "stale policy write"); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale write should conflict, got %v", err)
	}
	if !s.CanDownloadSubmissionTestdata(reader, p.Slug) {
		t.Fatal("viewer was not granted downloads by explicit policy")
	}
	if s.CanDownloadSubmissionTestdata(stranger, p.Slug) {
		t.Fatal("policy must not grant problem view")
	}
	if !s.CanDownloadSubmissionTestdata(owner, p.Slug) {
		t.Fatal("owner must retain download permission")
	}
	if _, err = s.BatchGrants(owner, p.Slug, BatchGrantInput{ExpectedRevision: enabled.RevisionNo, Subjects: []GrantSubject{{Kind: SubjectUser, ID: stranger}}, Permissions: []Permission{PermissionView}, Effect: "allow", Reason: "add another viewer"}); err != nil {
		t.Fatal(err)
	}
	acl, _ = s.ACL(owner, p.Slug)
	if !acl.TestdataDownloadsEnabled {
		t.Fatal("grant edit reset the policy")
	}
	branches := []LocalizedContent{{Branch: "Default", Title: "Updated policy"}}
	editor, _ := s.Editor(owner, p.Slug)
	if _, err = s.PatchEditor(owner, p.Slug, EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: "edit content"}}); err != nil {
		t.Fatal(err)
	}
	acl, _ = s.ACL(owner, p.Slug)
	if !acl.TestdataDownloadsEnabled {
		t.Fatal("content edit reset the policy")
	}
	if _, err = s.RestoreACL(owner, p.Slug, first.ID, acl.RevisionNo, "restore disabled policy"); err != nil {
		t.Fatal(err)
	}
	acl, _ = s.ACL(owner, p.Slug)
	if acl.TestdataDownloadsEnabled || s.CanDownloadSubmissionTestdata(reader, p.Slug) {
		t.Fatal("ACL restore did not restore disabled setting")
	}
	if !s.CanDownloadSubmissionTestdata(owner, p.Slug) {
		t.Fatal("ACL restore revoked owner's normal permission")
	}
}
