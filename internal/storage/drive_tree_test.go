package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestDriveRestoreSelectedNestedFileAfterDirectoryDelete(t *testing.T) {
	ctx := context.Background()
	service, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	record, err := service.PrepareUserData(ctx, owner, "folder/note.txt", "historical", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	uploadID := uuid.New()
	upload, err := service.ApplyDriveOperation(ctx, owner, "Owner", 0, uploadID, "upload", "", TreeOperation{
		Action: "upload", Additions: []TreeEntry{{ID: record.ID, Path: "folder/note.txt", Name: "note.txt", Kind: TreeFile, FileID: record.ID, Size: record.Size, CreatedAt: record.CreatedAt, ContentType: record.ContentType, Checksum: record.Checksum}},
	}, []FileRecord{*record})
	if err != nil || upload.Revision != 1 {
		t.Fatalf("upload: result=%+v err=%v", upload, err)
	}
	page, err := service.ListDriveEntries(ctx, owner, "Owner", "folder", "", 1, 50)
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("folder listing: page=%+v err=%v", page, err)
	}
	fileID := page.Items[0].ID
	root, err := service.ListDriveEntries(ctx, owner, "Owner", "", "", 1, 50)
	if err != nil || len(root.Items) != 1 {
		t.Fatalf("root listing: page=%+v err=%v", root, err)
	}
	deleteID := uuid.New()
	deleted, err := service.ApplyDriveOperation(ctx, owner, "Owner", 1, deleteID, "delete", "delete folder", TreeOperation{
		Action: "delete", EntryIDs: []string{root.Items[0].ID},
	}, nil)
	if err != nil || deleted.Revision != 2 {
		t.Fatalf("delete: result=%+v err=%v", deleted, err)
	}
	restored, err := service.RestoreDriveEntries(ctx, owner, "Owner", 2, uuid.New(), deleteID, "before", []string{fileID}, "", false, "restore selected file")
	if err != nil || restored.Revision != 3 {
		t.Fatalf("restore: result=%+v err=%v", restored, err)
	}
	root, err = service.ListDriveEntries(ctx, owner, "Owner", "", "", 1, 50)
	if err != nil || len(root.Items) != 1 || root.Items[0].Kind != TreeDirectory || root.Items[0].ID == "dir:folder" {
		t.Fatalf("restored parent was not materialized: page=%+v err=%v", root, err)
	}
	page, err = service.ListDriveEntries(ctx, owner, "Owner", "folder", "", 1, 50)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != fileID || page.Items[0].FileID != record.ID {
		t.Fatalf("restored file identity/content reference changed: page=%+v err=%v", page, err)
	}
}

func TestDriveOperationIdempotencyFingerprint(t *testing.T) {
	ctx := context.Background()
	service, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	opID := uuid.New()
	upload := func(name, data string) (DriveMutationResult, error) {
		record, err := service.PrepareUserData(ctx, owner, name, data, "text/plain")
		if err != nil {
			return DriveMutationResult{}, err
		}
		return service.ApplyDriveOperation(ctx, owner, "Owner", 0, opID, "upload", "", TreeOperation{
			Action: "upload", Additions: []TreeEntry{{ID: record.ID, Path: name, Name: name, Kind: TreeFile, FileID: record.ID, Size: record.Size, CreatedAt: record.CreatedAt, ContentType: record.ContentType, Checksum: record.Checksum}},
		}, []FileRecord{*record})
	}
	first, err := upload("one.txt", "same bytes")
	if err != nil || first.Revision != 1 || len(first.Items) != 1 {
		t.Fatalf("first upload: result=%+v err=%v", first, err)
	}
	replay, err := upload("one.txt", "same bytes")
	if err != nil || replay.Revision != 1 || len(replay.Items) != 1 || replay.Items[0].FileID != first.Items[0].FileID {
		t.Fatalf("exact retry: result=%+v err=%v", replay, err)
	}
	if _, err := upload("two.txt", "same bytes"); !errors.Is(err, ErrDriveOperationConflict) {
		t.Fatalf("reused operation id with changed path must conflict, got %v", err)
	}
	history, err := service.DriveHistory(ctx, owner, "Owner", 1, 30)
	if err != nil || history.Total != 1 {
		t.Fatalf("history should contain only one committed upload: page=%+v err=%v", history, err)
	}
}

func TestDriveHistoryChangesPagesWholeOperationAndHidesForeignOperations(t *testing.T) {
	ctx := context.Background()
	service, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner, foreign := uuid.New(), uuid.New()
	record, err := service.PrepareUserData(ctx, owner, "folder/note.txt", "contents", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	opID := uuid.New()
	_, err = service.ApplyDriveOperation(ctx, owner, "Owner", 0, opID, "upload", "", TreeOperation{
		Action: "upload", Additions: []TreeEntry{
			{ID: "dir:folder", Path: "folder", Name: "folder", Kind: TreeDirectory},
			{ID: record.ID, Path: "folder/note.txt", Name: "note.txt", Kind: TreeFile, FileID: record.ID, Size: record.Size, CreatedAt: record.CreatedAt, ContentType: record.ContentType, Checksum: record.Checksum},
		},
	}, []FileRecord{*record})
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.DriveHistoryChanges(ctx, owner, opID, 1, 1)
	if err != nil || first.Total != 2 || first.Page != 1 || first.PageSize != 1 || len(first.Items) != 1 || first.Items[0].Kind != "add" || first.Items[0].After == nil {
		t.Fatalf("first operation-wide page: %+v err=%v", first, err)
	}
	second, err := service.DriveHistoryChanges(ctx, owner, opID, 2, 1)
	if err != nil || second.Total != 2 || len(second.Items) != 1 || second.Items[0].After == nil || second.Items[0].After.Path != "folder/note.txt" {
		t.Fatalf("second operation-wide page should include inner file: %+v err=%v", second, err)
	}
	empty, err := service.DriveHistoryChanges(ctx, owner, opID, 3, 1)
	if err != nil || empty.Total != 2 || len(empty.Items) != 0 {
		t.Fatalf("past-end page: %+v err=%v", empty, err)
	}
	_, err = service.DriveHistoryChanges(ctx, foreign, opID, 1, 50)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign operation must look missing, got %v", err)
	}
	_, err = service.DriveHistoryChanges(ctx, owner, uuid.New(), 1, 50)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown operation should be missing, got %v", err)
	}
}

func TestDriveStaleUploadRebasesButRenameRemainsStrict(t *testing.T) {
	ctx := context.Background()
	service, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	put := func(name string) (DriveMutationResult, error) {
		record, err := service.PrepareUserData(ctx, owner, name, name, "text/plain")
		if err != nil {
			return DriveMutationResult{}, err
		}
		entry := TreeEntry{ID: record.ID, Path: name, Name: name, Kind: TreeFile, FileID: record.ID, Size: record.Size, CreatedAt: record.CreatedAt, ContentType: record.ContentType, Checksum: record.Checksum}
		return service.ApplyDriveOperation(ctx, owner, "Owner", 0, uuid.New(), "upload", "", TreeOperation{Action: "upload", Additions: []TreeEntry{entry}}, []FileRecord{*record})
	}
	if _, err := put("a.txt"); err != nil {
		t.Fatal(err)
	}
	if got, err := put("b.txt"); err != nil || got.Revision != 2 {
		t.Fatalf("stale upload did not rebase: result=%+v err=%v", got, err)
	}
	page, err := service.ListDriveEntries(ctx, owner, "Owner", "", "", 1, 50)
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("stale upload lost current entries: page=%+v err=%v", page, err)
	}
	if _, err := service.ApplyDriveOperation(ctx, owner, "Owner", 0, uuid.New(), "rename", "stale rename", TreeOperation{Action: "rename", EntryIDs: []string{page.Items[0].ID}, Name: "renamed.txt"}, nil); !errors.Is(err, ErrDriveRevisionConflict) {
		t.Fatalf("stale rename should remain strict, got %v", err)
	}
}

func TestPersonalDriveFoldersPersistAfterLastFileAndKeepIdentityOnMove(t *testing.T) {
	ctx := context.Background()
	service, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	record, err := service.PrepareUserData(ctx, owner, "folder/x.txt", "x", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	upload, err := service.ApplyDriveOperation(ctx, owner, "Owner", 0, uuid.New(), "upload", "", TreeOperation{Action: "upload", Additions: []TreeEntry{{ID: record.ID, Path: "folder/x.txt", Name: "x.txt", Kind: TreeFile, FileID: record.ID, Size: record.Size, CreatedAt: record.CreatedAt, Checksum: record.Checksum}}}, []FileRecord{*record})
	if err != nil {
		t.Fatal(err)
	}
	root, err := service.ListDriveEntries(ctx, owner, "Owner", "", "", 1, 50)
	if err != nil || len(root.Items) != 1 {
		t.Fatalf("root after upload: %+v err=%v", root, err)
	}
	folderID := root.Items[0].ID
	children, err := service.ListDriveEntries(ctx, owner, "Owner", "folder", "", 1, 50)
	if err != nil || len(children.Items) != 1 {
		t.Fatalf("folder after upload: %+v err=%v", children, err)
	}
	deleted, err := service.ApplyDriveOperation(ctx, owner, "Owner", upload.Revision, uuid.New(), "delete", "remove file", TreeOperation{Action: "delete", EntryIDs: []string{children.Items[0].ID}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, err = service.ListDriveEntries(ctx, owner, "Owner", "", "", 1, 50)
	if err != nil || len(root.Items) != 1 || root.Items[0].ID != folderID {
		t.Fatalf("empty folder should persist with stable ID: %+v err=%v", root, err)
	}
	mkdir, err := service.ApplyDriveOperation(ctx, owner, "Owner", deleted.Revision, uuid.New(), "mkdir", "", TreeOperation{Action: "mkdir", DestinationPath: "", Name: "target"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := service.ApplyDriveOperation(ctx, owner, "Owner", mkdir.Revision, uuid.New(), "move", "cut paste", TreeOperation{Action: "move", EntryIDs: []string{folderID}, DestinationPath: "target"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	inside, err := service.ListDriveEntries(ctx, owner, "Owner", "target", "", 1, 50)
	if err != nil || len(inside.Items) != 1 || inside.Items[0].Path != "target/folder" || inside.Items[0].ID != folderID {
		t.Fatalf("folder move must preserve its entry identity: %+v rev=%d err=%v", inside, moved.Revision, err)
	}
}
