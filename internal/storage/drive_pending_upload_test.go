package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func pendingUploadFixture(t *testing.T) (*Service, uuid.UUID, uuid.UUID, *FileRecord, TreeEntry) {
	t.Helper()
	ctx := context.Background()
	s, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	drive, err := s.EnsureUserDrive(ctx, owner, "Owner")
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.PrepareUserData(ctx, owner, "same.txt", "old bytes", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	entry := TreeEntry{ID: old.ID, Path: "same.txt", Name: "same.txt", Kind: TreeFile, FileID: old.ID, Size: old.Size, CreatedAt: old.CreatedAt, ContentType: old.ContentType, Checksum: old.Checksum}
	if _, err = s.ApplyDriveOperation(ctx, owner, "Owner", drive.RevisionNo, uuid.New(), "upload", "", TreeOperation{Action: "upload", Additions: []TreeEntry{entry}}, []FileRecord{*old}); err != nil {
		t.Fatal(err)
	}
	incoming, err := s.PrepareUserData(ctx, owner, "same.txt", "incoming link bytes", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	add := TreeEntry{ID: incoming.ID, Path: "same.txt", Name: "same.txt", Kind: TreeFile, FileID: incoming.ID, Size: incoming.Size, CreatedAt: incoming.CreatedAt, ContentType: incoming.ContentType, Checksum: incoming.Checksum}
	opID := uuid.New()
	if err = s.StageDriveUpload(ctx, owner, opID, 1, "", []TreeEntry{add}, []FileRecord{*incoming}); err != nil {
		t.Fatal(err)
	}
	return s, owner, opID, incoming, entry
}

func TestPendingDriveUploadReplaceReplayAndOwnerFiltering(t *testing.T) {
	ctx := context.Background()
	s, owner, opID, incoming, _ := pendingUploadFixture(t)
	other := uuid.New()
	if _, err := s.PendingDriveUpload(ctx, other, opID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending upload owner filter: %v", err)
	}
	_, conflict, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", opID, nil)
	if err != nil || conflict == nil || conflict.ChoiceIndex != 0 || !conflict.Conflict.CanReplace {
		t.Fatalf("initial conflict: conflict=%+v err=%v", conflict, err)
	}
	choice := DriveUploadChoice{Index: 0, Path: conflict.Conflict.Existing.Path, ExistingID: conflict.Conflict.Existing.ID, Action: "replace"}
	result, conflict, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", opID, []DriveUploadChoice{choice})
	if err != nil || conflict != nil || result.Revision != 2 {
		t.Fatalf("replace: result=%+v conflict=%+v err=%v", result, conflict, err)
	}
	replay, conflict, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", opID, []DriveUploadChoice{choice})
	if err != nil || conflict != nil || replay.Revision != result.Revision {
		t.Fatalf("replay: result=%+v conflict=%+v err=%v", replay, conflict, err)
	}
	s.mu.RLock()
	stored := s.files[incoming.ID]
	content := ""
	if stored != nil {
		content = stored.content
	}
	s.mu.RUnlock()
	if content != "incoming link bytes" {
		t.Fatalf("committed bytes were not retained: %q", content)
	}
	page, err := s.ListDriveEntries(ctx, owner, "Owner", "", "", 1, 10)
	if err != nil || len(page.Items) != 1 || page.Items[0].FileID != incoming.ID {
		t.Fatalf("tree after replace: page=%+v err=%v", page, err)
	}
}

func TestPendingDriveUploadRenamesBothEntriesAtomically(t *testing.T) {
	ctx := context.Background()
	s, owner, opID, incoming, _ := pendingUploadFixture(t)
	_, conflict, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", opID, nil)
	if err != nil || conflict == nil {
		t.Fatalf("initial conflict: %+v %v", conflict, err)
	}
	choice := DriveUploadChoice{Index: 0, Path: conflict.Conflict.Existing.Path, ExistingID: conflict.Conflict.Existing.ID, Action: "rename", ExistingName: "old.txt", IncomingName: "new.txt"}
	result, next, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", opID, []DriveUploadChoice{choice})
	if err != nil || next != nil || result.Revision != 2 {
		t.Fatalf("rename: result=%+v conflict=%+v err=%v", result, next, err)
	}
	page, err := s.ListDriveEntries(ctx, owner, "Owner", "", "", 1, 10)
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("renamed tree: %+v %v", page, err)
	}
	paths := map[string]string{}
	for _, item := range page.Items {
		paths[item.Path] = item.FileID
	}
	if paths["old.txt"] == "" || paths["new.txt"] != incoming.ID {
		t.Fatalf("rename did not preserve both identities: %+v", paths)
	}
}

func TestPendingDriveUploadDiscardIsTerminalNoOpAndStaleDecisionConflicts(t *testing.T) {
	ctx := context.Background()
	s, owner, opID, _, original := pendingUploadFixture(t)
	_, conflict, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", opID, nil)
	if err != nil || conflict == nil {
		t.Fatalf("initial conflict: %+v %v", conflict, err)
	}
	choice := DriveUploadChoice{Index: 0, Path: conflict.Conflict.Existing.Path, ExistingID: conflict.Conflict.Existing.ID, Action: "discard"}
	result, next, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", opID, []DriveUploadChoice{choice})
	if err != nil || next != nil || result.Revision != 1 {
		t.Fatalf("discard: result=%+v conflict=%+v err=%v", result, next, err)
	}
	replay, _, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", opID, []DriveUploadChoice{choice})
	if err != nil || replay.Revision != 1 {
		t.Fatalf("discard replay: %+v %v", replay, err)
	}
	if _, _, err = s.ApplyPendingDriveUpload(ctx, owner, "Owner", opID, nil); !errors.Is(err, ErrDriveOperationConflict) {
		t.Fatalf("terminal upload was resurrected: %v", err)
	}
	if _, err = s.ListDriveEntries(ctx, owner, "Owner", "", "", 1, 10); err != nil {
		t.Fatal(err)
	}
	// A second staged batch must not replace a different current identity after
	// the conflict response was shown.
	secondID := uuid.New()
	second, err := s.PrepareUserData(ctx, owner, "same.txt", "new third party", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	newEntry := TreeEntry{ID: second.ID, Path: "same.txt", Name: "same.txt", Kind: TreeFile, FileID: second.ID, Size: second.Size, CreatedAt: second.CreatedAt, ContentType: second.ContentType, Checksum: second.Checksum}
	if _, err = s.ApplyDriveOperation(ctx, owner, "Owner", 1, secondID, "upload", "", TreeOperation{Action: "upload", Replace: true, Additions: []TreeEntry{newEntry}}, []FileRecord{*second}); err != nil {
		t.Fatal(err)
	}
	third, err := s.PrepareUserData(ctx, owner, "same.txt", "pending third", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	thirdEntry := TreeEntry{ID: third.ID, Path: "same.txt", Name: "same.txt", Kind: TreeFile, FileID: third.ID, Size: third.Size, CreatedAt: third.CreatedAt}
	thirdOp := uuid.New()
	if err = s.StageDriveUpload(ctx, owner, thirdOp, 2, "", []TreeEntry{thirdEntry}, []FileRecord{*third}); err != nil {
		t.Fatal(err)
	}
	_, initial, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", thirdOp, nil)
	if err != nil || initial == nil {
		t.Fatalf("second initial conflict: %+v %v", initial, err)
	}
	oldChoice := DriveUploadChoice{Index: 0, Path: original.Path, ExistingID: initial.Conflict.Existing.ID + "stale", Action: "replace"}
	_, stale, err := s.ApplyPendingDriveUpload(ctx, owner, "Owner", thirdOp, []DriveUploadChoice{oldChoice})
	if err != nil || stale == nil || stale.ChoiceIndex != 0 {
		t.Fatalf("stale choice should return fresh conflict: %+v %v", stale, err)
	}
	current, _ := s.ListDriveEntries(ctx, owner, "Owner", "", "", 1, 10)
	if len(current.Items) != 1 || current.Items[0].FileID != second.ID {
		t.Fatalf("stale choice overwrote current entry: %+v", current.Items)
	}
}
