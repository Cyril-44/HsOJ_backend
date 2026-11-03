package storage

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

func TestProblemTreeOperationsPreserveMovesAndCloneCopies(t *testing.T) {
	ctx := context.Background()
	owner, editor, slug := uuid.New(), uuid.New(), "problem-tree-operations"
	s, _ := New("", "", "", "", false, nil)
	p := wireProblemWorkspace(t, s, nil, owner, slug)
	if _, err := p.BatchGrants(owner, slug, problem.BatchGrantInput{
		Subjects:    []problem.GrantSubject{{Kind: problem.SubjectUser, ID: editor}},
		Permissions: []problem.Permission{problem.PermissionEdit}, Effect: "allow",
		Reason: "tree fixture editor",
	}); err != nil {
		t.Fatal(err)
	}
	prepare := func(name, content string) FileRecord {
		file, err := s.PrepareProblemFile(ctx, editor, slug, name, content, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		return *file
	}
	files := []FileRecord{
		prepare("src/input.in", "input bytes"),
		prepare("src/nested/output.ans", "answer bytes"),
		prepare("src/nested/.keep", ""),
	}
	if err := s.CommitProblemFiles(ctx, editor, slug, uuid.New(), "upload", "tree fixture", files, nil); err != nil {
		t.Fatal(err)
	}
	apply := func(action string, ids []string, destination, name string) {
		t.Helper()
		err := s.ApplyProblemTreeOperation(ctx, owner, slug, uuid.New(), TreeOperation{
			Action: action, EntryIDs: ids, DestinationPath: destination, Name: name,
		}, "tree operation fixture", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	apply("mkdir", nil, "", "dest")
	apply("mkdir", nil, "", "copies")
	apply("mkdir", nil, "", "empty")

	originalIDs := map[string]string{}
	for _, file := range s.ProblemFiles(slug) {
		originalIDs[file.Path] = file.ID
	}
	if err := s.ApplyProblemTreeOperation(ctx, owner, slug, uuid.New(), TreeOperation{
		Action: "move", EntryIDs: []string{"dir:src"}, DestinationPath: "dest",
	}, "move source folder", nil); err != nil {
		t.Fatal(err)
	}
	moved := map[string]FileRecord{}
	for _, file := range s.ProblemFiles(slug) {
		moved[file.Path] = file
	}
	if moved["dest/src/input.in"].ID != originalIDs["src/input.in"] ||
		moved["dest/src/nested/output.ans"].ID != originalIDs["src/nested/output.ans"] {
		t.Fatal("folder move changed immutable file identities")
	}
	if moved["dest/src/nested/.keep"].ID != originalIDs["src/nested/.keep"] {
		t.Fatal("folder move did not preserve its empty-directory marker")
	}

	apply("copy", []string{"dir:dest/src", "dir:empty"}, "copies", "")
	current := map[string]FileRecord{}
	for _, file := range s.ProblemFiles(slug) {
		current[file.Path] = file
	}
	for _, originalPath := range []string{"dest/src/input.in", "dest/src/nested/output.ans"} {
		copyPath := path.Join("copies", "src", strings.TrimPrefix(originalPath, "dest/src/"))
		original, copied := moved[originalPath], current[copyPath]
		if copied.ID == "" || copied.ID == original.ID || copied.ID != copied.ObjectKey || copied.OwnerID != owner {
			t.Fatalf("copy did not receive an independent actor-owned UUID: %+v", copied)
		}
		if raw, err := s.Get(ctx, copied.ID); err != nil || raw != original.content {
			t.Fatalf("copied object content differs: %q, %v", raw, err)
		}
	}
	if current["copies/src/nested/.keep"].ID == moved["dest/src/nested/.keep"].ID {
		t.Fatal("copied folder reused the source .keep registry identity")
	}
	if current["copies/empty/.keep"].ID == current["empty/.keep"].ID {
		t.Fatal("copied empty directory reused its source marker")
	}

	before := append([]FileRecord{}, s.ProblemFiles(slug)...)
	err := s.ApplyProblemTreeOperation(ctx, owner, slug, uuid.New(), TreeOperation{
		Action: "copy", EntryIDs: []string{"dir:dest/src"}, DestinationPath: "copies",
	}, "collision", nil)
	if !errors.Is(err, ErrHistoryConflict) {
		t.Fatalf("destination collision accepted: %v", err)
	}
	if after := s.ProblemFiles(slug); len(after) != len(before) {
		t.Fatal("failed copy changed the current manifest")
	}
}

func TestSelectedProblemTreeRestoreMergesAndReplacesOnlyExplicitCollisions(t *testing.T) {
	ctx := context.Background()
	owner, slug := uuid.New(), "problem-tree-restore"
	s, _ := New("", "", "", "", false, nil)
	p := wireProblemWorkspace(t, s, nil, owner, slug)
	old, err := s.PrepareProblemFile(ctx, owner, slug, "folder/old.in", "old bytes", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	marker, err := s.PrepareProblemFile(ctx, owner, slug, "folder/nested/.keep", "", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CommitProblemFiles(ctx, owner, slug, uuid.New(), "upload", "initial snapshot", []FileRecord{*old, *marker}, nil); err != nil {
		t.Fatal(err)
	}
	original, _ := p.Editor(owner, slug)
	sourceFiles := s.ProblemFiles(slug)
	if err := s.DeleteProblemFiles(ctx, owner, slug, []string{old.ID}, "remove old file", nil); err != nil {
		t.Fatal(err)
	}
	newChild, err := s.PrepareProblemFile(ctx, owner, slug, "folder/new.in", "new bytes", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CommitProblemFiles(ctx, owner, slug, uuid.New(), "upload", "new child", []FileRecord{*newChild}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RestoreProblemTreeFiles(ctx, owner, slug, uuid.New(), original.CurrentRevision.FileManifestID,
		[]string{"folder"}, sourceFiles, false, "restore folder selection", nil); err != nil {
		t.Fatal(err)
	}
	current := map[string]FileRecord{}
	for _, file := range s.ProblemFiles(slug) {
		current[file.Path] = file
	}
	if current["folder/old.in"].ID != old.ID || current["folder/new.in"].ID != newChild.ID || current["folder/nested/.keep"].ID != marker.ID {
		t.Fatal("selected folder restore lost old entries or newer unrelated children")
	}

	if err := s.DeleteProblemFiles(ctx, owner, slug, []string{old.ID}, "recreate path", nil); err != nil {
		t.Fatal(err)
	}
	replacement, err := s.PrepareProblemFile(ctx, owner, slug, "folder/old.in", "replacement bytes", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CommitProblemFiles(ctx, owner, slug, uuid.New(), "upload", "replacement", []FileRecord{*replacement}, nil); err != nil {
		t.Fatal(err)
	}
	beforeConflict := append([]FileRecord{}, s.ProblemFiles(slug)...)
	err = s.RestoreProblemTreeFiles(ctx, owner, slug, uuid.New(), original.CurrentRevision.FileManifestID,
		[]string{"folder/old.in"}, sourceFiles, false, "conflicting restore", nil)
	if !errors.Is(err, ErrHistoryConflict) {
		t.Fatalf("restore replaced an occupied path without explicit replace: %v", err)
	}
	if got := s.ProblemFiles(slug); len(got) != len(beforeConflict) {
		t.Fatal("conflicting restore changed the manifest")
	}
	if err := s.RestoreProblemTreeFiles(ctx, owner, slug, uuid.New(), original.CurrentRevision.FileManifestID,
		[]string{"folder/old.in"}, sourceFiles, true, "replace conflicting restore", nil); err != nil {
		t.Fatal(err)
	}
	current = map[string]FileRecord{}
	for _, file := range s.ProblemFiles(slug) {
		current[file.Path] = file
	}
	if current["folder/old.in"].ID != old.ID || current["folder/new.in"].ID != newChild.ID {
		t.Fatal("explicit replacement failed or removed unrelated current children")
	}
	latest, _ := p.Editor(owner, slug)
	if latest.PublishedRevisionID != original.PublishedRevisionID {
		t.Fatal("selected file restore changed the published head")
	}
}

func TestProblemTreeOperationAlwaysInvokesAuthorizationGuard(t *testing.T) {
	ctx := context.Background()
	owner, slug := uuid.New(), "problem-tree-guard"
	s, _ := New("", "", "", "", false, nil)
	wireProblemWorkspace(t, s, nil, owner, slug)
	checks := 0
	err := s.ApplyProblemTreeOperation(ctx, owner, slug, uuid.New(), TreeOperation{
		Action: "mkdir", Name: "denied",
	}, "permission regression", func(_ *sql.Tx, removed []uuid.UUID) error {
		checks++
		if len(removed) != 0 {
			t.Fatal("mkdir unexpectedly removed files")
		}
		return ErrForbidden
	})
	if !errors.Is(err, ErrForbidden) || checks != 1 || len(s.ProblemFiles(slug)) != 0 {
		t.Fatalf("mkdir skipped its authorization guard: err=%v checks=%d files=%d", err, checks, len(s.ProblemFiles(slug)))
	}
}
