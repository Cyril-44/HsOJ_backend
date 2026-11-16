package storage

import (
	"errors"
	"testing"
	"time"
)

func plannerID() func() string {
	n := 0
	return func() string { n++; return "new-dir-" + string(rune('a'+n)) }
}
func uploadFile(id, name string) TreeEntry {
	return TreeEntry{ID: "stage-" + id, FileID: "file-" + id, Path: name, Name: name, Kind: TreeFile, Size: 1}
}
func verifier(id, fileID string) string {
	return driveUploadVerifier(TreeEntry{ID: id, FileID: fileID, Kind: TreeFile})
}

func TestPlanDriveUploadSequentialConflictsAndSkipTail(t *testing.T) {
	now := time.Now()
	current := []TreeEntry{{ID: "old-a", FileID: "blob-a", Path: "a.txt", Name: "a.txt", Kind: TreeFile, Size: 2}, {ID: "old-b", FileID: "blob-b", Path: "b.txt", Name: "b.txt", Kind: TreeFile, Size: 3}}
	add := []TreeEntry{uploadFile("1", "a.txt"), uploadFile("2", "b.txt"), uploadFile("3", "c.txt")}
	plan, conflict, err := planDriveUpload(current, "", add, nil, plannerID(), now)
	if err != nil || conflict == nil || conflict.ChoiceIndex != 0 || conflict.Conflict.Existing.ID != verifier("old-a", "blob-a") || len(conflict.Conflict.Existing.ID) != 64 {
		t.Fatalf("first conflict: %#v %v", conflict, err)
	}
	choices := []DriveUploadChoice{{Index: 0, Path: "a.txt", ExistingID: verifier("old-a", "blob-a"), Action: "discard"}}
	_, conflict, err = planDriveUpload(current, "", add, choices, plannerID(), now)
	if err != nil || conflict == nil || conflict.ChoiceIndex != 1 {
		t.Fatalf("second conflict: %#v %v", conflict, err)
	}
	choices = append(choices, DriveUploadChoice{Index: 1, Path: "b.txt", ExistingID: verifier("old-b", "blob-b"), Action: "replace"})
	plan, conflict, err = planDriveUpload(current, "", add, choices, plannerID(), now)
	if err != nil || conflict != nil {
		t.Fatalf("resolved: conflict=%#v err=%v", conflict, err)
	}
	if findTreePath(plan.Entries, "a.txt") < 0 || plan.Entries[findTreePath(plan.Entries, "a.txt")].FileID != "blob-a" {
		t.Fatal("skip removed existing item")
	}
	if findTreePath(plan.Entries, "b.txt") < 0 || plan.Entries[findTreePath(plan.Entries, "b.txt")].FileID != "file-2" || findTreePath(plan.Entries, "c.txt") < 0 {
		t.Fatalf("replace/tail missing: %#v", plan.Entries)
	}
}

func TestPlanDriveUploadRenameBothAndPreservesSubtree(t *testing.T) {
	current := []TreeEntry{{ID: "dir", Path: "docs", Name: "docs", Kind: TreeDirectory}, {ID: "old", FileID: "blob", Path: "docs/a.txt", Name: "a.txt", Kind: TreeFile}}
	add := []TreeEntry{uploadFile("x", "docs/a.txt"), uploadFile("tail", "docs/b.txt")}
	choice := DriveUploadChoice{Index: 0, Path: "docs/a.txt", ExistingID: verifier("old", "blob"), Action: "rename", ExistingName: "prior.txt", IncomingName: "new.txt"}
	plan, conflict, err := planDriveUpload(current, "", add, []DriveUploadChoice{choice}, plannerID(), time.Now())
	if err != nil || conflict != nil {
		t.Fatalf("plan conflict=%#v err=%v", conflict, err)
	}
	for _, p := range []string{"docs/prior.txt", "docs/new.txt", "docs/b.txt"} {
		if findTreePath(plan.Entries, p) < 0 {
			t.Errorf("missing %q", p)
		}
	}
}

func TestPlanDriveUploadRejectsStaleChoiceAndInvalidRename(t *testing.T) {
	current := []TreeEntry{{ID: "old", FileID: "blob", Path: "a.txt", Name: "a.txt", Kind: TreeFile}}
	add := []TreeEntry{uploadFile("x", "a.txt")}
	_, conflict, err := planDriveUpload(current, "", add, []DriveUploadChoice{{Index: 0, Path: "a.txt", ExistingID: "wrong", Action: "replace"}}, plannerID(), time.Now())
	if err != nil || conflict == nil || conflict.ChoiceIndex != 0 {
		t.Fatalf("stale choice was applied: %#v %v", conflict, err)
	}
	_, _, err = planDriveUpload(current, "", add, []DriveUploadChoice{{Index: 0, Path: "a.txt", ExistingID: verifier("old", "blob"), Action: "rename", ExistingName: "../bad", IncomingName: "new.txt"}}, plannerID(), time.Now())
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid rename error=%v", err)
	}
	_, _, err = planDriveUpload(current, "", add, []DriveUploadChoice{{Index: 0, Path: "a.txt", ExistingID: verifier("old", "blob"), Action: "replace"}}, plannerID(), time.Now())
	if err != nil {
		t.Fatalf("explicit exact replace rejected: %v", err)
	}
}

func TestPlanDriveUploadVerifierTracksFileVersion(t *testing.T) {
	current := []TreeEntry{{ID: "same-entry", FileID: "old-version", Path: "a.txt", Name: "a.txt", Kind: TreeFile}}
	add := []TreeEntry{uploadFile("x", "a.txt")}
	_, conflict, err := planDriveUpload(current, "", add, nil, plannerID(), time.Now())
	if err != nil || conflict == nil || conflict.Conflict.Existing.ID != verifier("same-entry", "old-version") || len(conflict.Conflict.Existing.ID) != 64 {
		t.Fatalf("version verifier: %#v %v", conflict, err)
	}
	_, conflict, err = planDriveUpload(current, "", add, []DriveUploadChoice{{Index: 0, Path: "a.txt", ExistingID: verifier("same-entry", "new-version"), Action: "replace"}}, plannerID(), time.Now())
	if err != nil || conflict == nil {
		t.Fatalf("stale version choice was applied: %#v %v", conflict, err)
	}
}

func TestPlanDriveUploadRenameDirectoryCollisionPreservesSubtree(t *testing.T) {
	current := []TreeEntry{{ID: "folder", Path: "docs", Name: "docs", Kind: TreeDirectory}, {ID: "old", FileID: "old-blob", Path: "docs/a.txt", Name: "a.txt", Kind: TreeFile}}
	add := []TreeEntry{uploadFile("folder", "docs")}
	choice := DriveUploadChoice{Index: 0, Path: "docs", ExistingID: verifier("folder", ""), Action: "rename", ExistingName: "prior", IncomingName: "new"}
	plan, conflict, err := planDriveUpload(current, "", add, []DriveUploadChoice{choice}, plannerID(), time.Now())
	if err != nil || conflict != nil {
		t.Fatalf("rename dir: %#v %v", conflict, err)
	}
	for _, p := range []string{"prior/a.txt", "new"} {
		if findTreePath(plan.Entries, p) < 0 {
			t.Errorf("missing %q", p)
		}
	}
}

func TestPlanDriveUploadRejectsOccupiedIncomingDirectoryName(t *testing.T) {
	current := []TreeEntry{
		{ID: "blocker", FileID: "blob", Path: "team", Name: "team", Kind: TreeFile},
		{ID: "other-dir", Path: "other", Name: "other", Kind: TreeDirectory},
	}
	add := []TreeEntry{uploadFile("report", "team/report.txt")}
	choice := DriveUploadChoice{Index: 0, Path: "team", ExistingID: verifier("blocker", "blob"), Action: "rename", ExistingName: "team-old", IncomingName: "other"}
	_, _, err := planDriveUpload(current, "", add, []DriveUploadChoice{choice}, plannerID(), time.Now())
	if !errors.Is(err, ErrTreeCollision) {
		t.Fatalf("occupied incoming directory name error=%v", err)
	}
}

func TestPlanDriveUploadCountsVanishedChoicesAndValidatesOrder(t *testing.T) {
	current := []TreeEntry{
		{ID: "b", FileID: "blob-b", Path: "b", Name: "b", Kind: TreeFile},
		{ID: "c", FileID: "blob-c", Path: "c", Name: "c", Kind: TreeFile},
	}
	add := []TreeEntry{uploadFile("a", "a"), uploadFile("new-b", "b"), uploadFile("new-c", "c"), uploadFile("d", "d")}
	choices := []DriveUploadChoice{
		{Index: 0, Path: "obsolete", ExistingID: verifier("old", "blob"), Action: "replace"},
		{Index: 1, Path: "b", ExistingID: verifier("b", "blob-b"), Action: "replace"},
	}
	_, conflict, err := planDriveUpload(current, "", add, choices, plannerID(), time.Now())
	if err != nil || conflict == nil || conflict.ChoiceIndex != 2 || conflict.Conflict.Index != 2 {
		t.Fatalf("ordered prefix conflict=%#v err=%v", conflict, err)
	}
	_, _, err = planDriveUpload(current, "", add, []DriveUploadChoice{choices[1], choices[0]}, plannerID(), time.Now())
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("out-of-order choices error=%v", err)
	}
	_, _, err = planDriveUpload(nil, "", add, []DriveUploadChoice{{Index: 0, Path: "obsolete", ExistingID: "x", Action: "wat"}}, plannerID(), time.Now())
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid vanished choice error=%v", err)
	}
}

func TestPlanDriveUploadSameBatchDuplicateAndFileBlockingParent(t *testing.T) {
	add := []TreeEntry{uploadFile("first", "dir"), uploadFile("second", "dir")}
	_, conflict, err := planDriveUpload(nil, "", add, nil, plannerID(), time.Now())
	if err != nil || conflict == nil || conflict.ChoiceIndex != 0 || conflict.Conflict.Existing.ID != verifier("stage-first", "file-first") {
		t.Fatalf("duplicate conflict=%#v err=%v", conflict, err)
	}
	_, conflict, err = planDriveUpload(nil, "", []TreeEntry{uploadFile("parent", "folder"), uploadFile("child", "folder/child.txt")}, nil, plannerID(), time.Now())
	if err != nil || conflict == nil || conflict.ChoiceIndex != 0 || conflict.Conflict.Existing.Path != "folder" || conflict.Conflict.CanReplace || conflict.Conflict.Incoming.Kind != TreeDirectory {
		t.Fatalf("parent blocker=%#v err=%v", conflict, err)
	}
	_, _, err = planDriveUpload(nil, "", []TreeEntry{uploadFile("parent", "folder"), uploadFile("child", "folder/child.txt")}, []DriveUploadChoice{{Index: 1, Path: "folder", ExistingID: verifier("stage-parent", "file-parent"), Action: "replace"}}, plannerID(), time.Now())
	if !errors.Is(err, ErrTreeCollision) {
		t.Fatalf("unsafe parent replacement error=%v", err)
	}
}
