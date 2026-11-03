package api

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func TestProblemTreeGuardRechecksEditPermissionForEmptyMutation(t *testing.T) {
	s := fixServer(t)
	owner, _ := fixUser(t, s, "problem-tree-guard-owner@files.local")
	editor, _ := fixUser(t, s, "problem-tree-guard-editor@files.local")
	slug := mustCreateProblem(t, s, owner, "problem-tree-guard", uuid.Nil, false, false)
	if _, err := grantProblem(s.problemService, owner, slug, problem.GrantInput{
		Subject: problem.SubjectUser, SubjectID: editor, Permission: problem.PermissionEdit,
		Effect: problem.EffectAllow, Reason: "delegate tree editing",
	}); err != nil {
		t.Fatal(err)
	}
	var blocked map[uuid.UUID][]problem.FileReference
	guard := s.problemTreeReferenceGuard(editor, slug, &blocked)
	if err := guard(nil, nil); err != nil {
		t.Fatalf("authorized empty mutation rejected: %v", err)
	}
	if _, err := grantProblem(s.problemService, owner, slug, problem.GrantInput{
		Subject: problem.SubjectUser, SubjectID: editor, Permission: problem.PermissionEdit,
		Effect: problem.EffectDeny, Reason: "revoke tree editing",
	}); err != nil {
		t.Fatal(err)
	}
	if err := guard(nil, nil); !errors.Is(err, storage.ErrForbidden) {
		t.Fatalf("permission revocation was not rechecked for mkdir-like operation: %v", err)
	}

	before, err := s.problemService.Editor(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	err = s.storageService.ApplyProblemTreeOperation(context.Background(), editor, slug, uuid.New(), storage.TreeOperation{
		Action: "mkdir", Name: "must-not-appear",
	}, "guarded directory", guard)
	if !errors.Is(err, storage.ErrForbidden) {
		t.Fatalf("tree operation did not fail closed after ACL change: %v", err)
	}
	after, err := s.problemService.Editor(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	if after.Version != before.Version || len(s.storageService.ProblemFiles(slug)) != 0 {
		t.Fatal("unauthorized operation appended a manifest or problem revision")
	}
}
