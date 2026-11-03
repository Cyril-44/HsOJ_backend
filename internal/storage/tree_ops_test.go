package storage

import (
	"errors"
	"testing"
	"time"
)

func treeFixture(t *testing.T) (func() string, time.Time, []TreeEntry) {
	t.Helper()
	next := 0
	newID := func() string { next++; return "entry-" + string(rune('a'+next-1)) }
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	entries := []TreeEntry{
		{ID: "dir-a", Path: "A", Name: "A", Kind: TreeDirectory, CreatedAt: now.Add(-time.Hour)},
		{ID: "file-one", Path: "A/one.txt", Name: "one.txt", Kind: TreeFile, FileID: "object-one", Size: 3, CreatedAt: now.Add(-time.Hour)},
		{ID: "dir-empty", Path: "empty", Name: "empty", Kind: TreeDirectory, CreatedAt: now.Add(-time.Minute)},
		{ID: "file-root", Path: "root.txt", Name: "root.txt", Kind: TreeFile, FileID: "object-root", Size: 4, CreatedAt: now.Add(-time.Hour)},
	}
	return newID, now, entries
}

func TestListTreeEntriesKeepsExplicitEmptyDirectoriesAndSorts(t *testing.T) {
	_, _, entries := treeFixture(t)
	got, err := ListTreeEntries(entries, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Name != "A" || got[1].Name != "empty" || got[2].Name != "root.txt" {
		t.Fatalf("unexpected root entries: %+v", got)
	}
	if got[1].Kind != TreeDirectory {
		t.Fatalf("empty folder lost: %+v", got[1])
	}
	children, err := ListTreeEntries(entries, "A", "ONE")
	if err != nil || len(children) != 1 || children[0].ID != "file-one" {
		t.Fatalf("case-insensitive directory filter: %+v %v", children, err)
	}
}

func TestPlanTreeRenameAndMovePreserveCreationTime(t *testing.T) {
	newID, now, entries := treeFixture(t)
	plan, err := PlanTreeOperation(entries, TreeOperation{Action: "rename", EntryIDs: []string{"file-root"}, Name: "ROOT.TXT"}, newID, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || plan.Changes[0].After.Path != "ROOT.TXT" || !plan.Changes[0].After.CreatedAt.Equal(entries[3].CreatedAt) {
		t.Fatalf("rename changed file identity metadata: %+v", plan)
	}
	plan, err = PlanTreeOperation(entries, TreeOperation{Action: "move", EntryIDs: []string{"dir-a"}, DestinationPath: "A"}, newID, now)
	if !errors.Is(err, ErrHistoryConflict) {
		t.Fatalf("self-descendant move accepted: %v", err)
	}
	plan, err = PlanTreeOperation(entries, TreeOperation{Action: "move", EntryIDs: []string{"dir-a"}, DestinationPath: ""}, newID, now)
	if err != nil || len(plan.Changes) != 0 {
		t.Fatalf("same-parent move should be a no-op: %+v %v", plan, err)
	}
}

func TestPlanTreeCopyCreatesNewEntriesAndRejectsSelfDescendant(t *testing.T) {
	newID, now, entries := treeFixture(t)
	plan, err := PlanTreeOperation(entries, TreeOperation{Action: "copy", EntryIDs: []string{"file-one"}, DestinationPath: "empty"}, newID, now)
	if err != nil {
		t.Fatal(err)
	}
	var copied TreeEntry
	for _, entry := range plan.Entries {
		if entry.Path == "empty/one.txt" {
			copied = entry
		}
	}
	if copied.ID == "" || copied.ID == "file-one" || copied.FileID != "object-one" || !copied.CreatedAt.Equal(now) {
		t.Fatalf("copy identity/content semantics wrong: %+v", copied)
	}
	if _, err := PlanTreeOperation(entries, TreeOperation{Action: "copy", EntryIDs: []string{"dir-a"}, DestinationPath: "A"}, newID, now); !errors.Is(err, ErrHistoryConflict) {
		t.Fatalf("copy into its descendant accepted: %v", err)
	}
}

func TestPlanTreeCopyRejectsDuplicateTargetPathsEvenWithReplace(t *testing.T) {
	newID, now, entries := treeFixture(t)
	entries = append(entries,
		TreeEntry{ID: "dir-b", Path: "B", Name: "B", Kind: TreeDirectory, CreatedAt: now},
		TreeEntry{ID: "file-two", Path: "B/one.txt", Name: "one.txt", Kind: TreeFile, FileID: "object-two", CreatedAt: now},
	)
	_, err := PlanTreeOperation(entries, TreeOperation{Action: "copy", EntryIDs: []string{"file-one", "file-two"}, DestinationPath: "empty", Replace: true}, newID, now)
	if !errors.Is(err, ErrHistoryConflict) {
		t.Fatalf("replacement silently overwrote one selected target: %v", err)
	}
}

func TestPlanTreeAdditionBatchRejectsFileAncestorConflictWithReplace(t *testing.T) {
	newID, now, entries := treeFixture(t)
	file := TreeEntry{ID: "file-parent", Path: "a", Name: "a", Kind: TreeFile, FileID: "object-parent"}
	child := TreeEntry{ID: "file-child", Path: "a/b", Name: "b", Kind: TreeFile, FileID: "object-child"}
	directory := TreeEntry{ID: "dir-a", Path: "a", Name: "a", Kind: TreeDirectory}
	for _, additions := range [][]TreeEntry{{file, child}, {child, file}, {directory, file}, {file, directory}} {
		_, err := PlanTreeOperation(entries, TreeOperation{Action: "extract", Additions: additions, Replace: true}, newID, now)
		if !errors.Is(err, ErrTreeCollision) {
			t.Fatalf("same-batch ancestor/path conflict accepted with replace: additions=%+v err=%v", additions, err)
		}
	}
}

func TestPlanTreeRestoreMergesSelectedHistoryAndPreservesNewChildren(t *testing.T) {
	newID, now, before := treeFixture(t)
	current := append(cloneTree(before),
		TreeEntry{ID: "file-new", Path: "A/new.txt", Name: "new.txt", Kind: TreeFile, FileID: "object-new", CreatedAt: now},
		TreeEntry{ID: "file-root-new", Path: "renamed.txt", Name: "renamed.txt", Kind: TreeFile, FileID: "object-root-new", CreatedAt: now},
	)
	plan, err := PlanTreeRestore(current, before, []string{"dir-a", "file-one"}, "", false, newID, now)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]TreeEntry{}
	for _, entry := range plan.Entries {
		paths[entry.Path] = entry
	}
	if paths["A/one.txt"].FileID != "object-one" || paths["A/new.txt"].FileID != "object-new" {
		t.Fatalf("restore failed to restore old file while preserving new child: %+v", plan.Entries)
	}
	if _, ok := paths["renamed.txt"]; !ok {
		t.Fatalf("unrelated current file was lost: %+v", plan.Entries)
	}
}

func TestPlanTreeRestoreRequiresExplicitReplacementForPathCollision(t *testing.T) {
	newID, now, before := treeFixture(t)
	current := cloneTree(before)
	for i, entry := range current {
		if entry.ID == "file-one" {
			current[i] = TreeEntry{ID: "file-collision", Path: "A/one.txt", Name: "one.txt", Kind: TreeFile, FileID: "new-object", CreatedAt: now}
		}
	}
	if _, err := PlanTreeRestore(current, before, []string{"file-one"}, "", false, newID, now); !errors.Is(err, ErrHistoryConflict) {
		t.Fatalf("restore collision accepted without explicit replace: %v", err)
	}
	plan, err := PlanTreeRestore(current, before, []string{"file-one"}, "", true, newID, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range plan.Entries {
		if entry.Path == "A/one.txt" && entry.FileID != "object-one" {
			t.Fatalf("historical file did not replace current collision: %+v", entry)
		}
	}
}

func TestPlanTreeAdditionsAreAtomicAndValidatePaths(t *testing.T) {
	newID, now, entries := treeFixture(t)
	additions := []TreeEntry{{ID: "staged-one", Path: "new/one.txt", Name: "one.txt", Kind: TreeFile, FileID: "object-new", Size: 1}}
	plan, err := PlanTreeOperation(entries, TreeOperation{Action: "upload", Additions: additions}, newID, now)
	if err != nil || len(plan.Changes) < 2 {
		t.Fatalf("nested upload should add folder and file: %+v %v", plan, err)
	}
	_, err = PlanTreeOperation(entries, TreeOperation{Action: "upload", Additions: []TreeEntry{
		{ID: "one", Path: "new/one.txt", Name: "one.txt", Kind: TreeFile, FileID: "object-new"},
		{ID: "two", Path: "root.txt", Name: "root.txt", Kind: TreeFile, FileID: "object-conflict"},
	}}, newID, now)
	if !errors.Is(err, ErrHistoryConflict) {
		t.Fatalf("late collision did not reject whole plan: %v", err)
	}
	_, err = PlanTreeOperation(entries, TreeOperation{Action: "upload", Additions: []TreeEntry{{ID: "bad", Path: "../escape", Name: "escape", Kind: TreeFile, FileID: "object"}}}, newID, now)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("path escape accepted: %v", err)
	}
}
