package storage

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"hsoj/internal/store"
)

// Uses an isolated database; optional live MinIO, otherwise an S3 HTTP fixture.
func TestLiveStorageCategoriesAndRestart(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	endpoint := os.Getenv("LIVE_MINIO_ENDPOINT")
	if dsn == "" {
		t.Skip("LIVE_DATABASE_URL required")
	}
	access, secret := os.Getenv("LIVE_MINIO_ACCESS"), os.Getenv("LIVE_MINIO_SECRET")
	if endpoint == "" {
		endpoint = s3Fixture(t)
		access = "fixture-access"
		secret = "fixture-secret"
	}
	ctx := context.Background()
	st, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	owner := uuid.New()
	_, err = st.DB.ExecContext(ctx, `INSERT INTO auth.users(id,email,password_hash) VALUES($1,$2,'fixture')`, owner, owner.String()+"@example.com")
	if err != nil {
		t.Fatal(err)
	}
	bucket := "storage-test-" + uuid.NewString()
	open := func() *Service {
		s, err := New(endpoint, access, secret, bucket, false, st.DB)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	defer func() {
		for object := range s.client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
			_ = s.client.RemoveObject(ctx, bucket, object.Key, minio.RemoveObjectOptions{})
		}
		_ = s.client.RemoveBucket(ctx, bucket)
	}()
	var files []FileRecord
	for _, category := range []Category{TestData, Assets, UserData} {
		file, err := s.Put(ctx, category, owner, "problem", "bytes-"+string(category), "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		if file.ObjectKey != file.ID {
			t.Fatal("wrong object key")
		}
		if _, err := s.client.StatObject(ctx, bucket, file.ObjectKey, minio.StatObjectOptions{}); err != nil {
			t.Fatalf("object missing: %v", err)
		}
		files = append(files, *file)
	}
	if _, err := s.AuthorizeDownload(owner, files[0].ID); err != ErrForbidden {
		t.Fatal("testdata must not be downloadable through the generic route")
	}
	drive, err := s.EnsureUserDrive(ctx, owner, "Storage")
	if err != nil {
		t.Fatal(err)
	}
	file, err := s.PrepareUserData(ctx, owner, "history.txt", "v1", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	entry := TreeEntry{ID: file.ID, Path: "history.txt", Name: "history.txt", Kind: TreeFile, FileID: file.ID, Size: file.Size, CreatedAt: file.CreatedAt, ContentType: file.ContentType, Checksum: file.Checksum}
	uploadID := uuid.New()
	upload, err := s.ApplyDriveOperation(ctx, owner, "Storage", drive.RevisionNo, uploadID, "upload", "initial fixture", TreeOperation{Action: "upload", Additions: []TreeEntry{entry}}, []FileRecord{*file})
	if err != nil {
		t.Fatal(err)
	}
	if len(upload.Items) != 1 || upload.Items[0].Kind != TreeFile {
		t.Fatalf("upload should return the canonical tree entry: %+v", upload)
	}
	entryID := upload.Items[0].ID
	restarted := open()
	for _, file := range files {
		record, err := restarted.AuthorizeDownload(owner, file.ID)
		if file.Category == TestData {
			if err != ErrForbidden {
				t.Fatalf("testdata download gate lost: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		} else if record.Category != file.Category || record.OwnerID != owner {
			t.Fatal("metadata lost at restart")
		}
		raw, err := restarted.Get(ctx, file.ID)
		if err != nil || raw != "bytes-"+string(file.Category) {
			t.Fatalf("content lost: %q %v", raw, err)
		}
	}
	page, err := restarted.ListDriveEntries(ctx, owner, "Storage", "", "", 1, 50)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != entryID || page.Items[0].FileID != file.ID || page.Revision != 1 {
		t.Fatalf("drive snapshot lost across restart: %+v %v", page, err)
	}
	rename, err := restarted.ApplyDriveOperation(ctx, owner, "Storage", 1, uuid.New(), "rename", "rename fixture", TreeOperation{Action: "rename", EntryIDs: []string{entryID}, Name: "renamed.txt"}, nil)
	if err != nil || rename.Revision != 2 {
		t.Fatalf("rename: %+v %v", rename, err)
	}
	history, err := restarted.DriveHistory(ctx, owner, "Storage", 1, 10)
	if err != nil || history.Total != 2 || len(history.Items) != 2 {
		t.Fatalf("whole-drive history: %+v %v", history, err)
	}
	restored, err := open().RestoreDriveEntries(ctx, owner, "Storage", 2, uuid.New(), history.Items[0].ID, "before", []string{entryID}, "", false, "restore previous path")
	if err != nil || restored.Revision != 3 {
		t.Fatal(err)
	}
	page, err = open().ListDriveEntries(ctx, owner, "Storage", "", "", 1, 50)
	if err != nil || len(page.Items) != 1 || page.Items[0].Path != "history.txt" || page.Items[0].ID != entryID {
		t.Fatalf("selected history restore: %+v %v", page, err)
	}
	if raw, err := restarted.Get(ctx, file.ID); err != nil || raw != "v1" {
		t.Fatalf("restore bytes: %q %v", raw, err)
	}
	if _, err := open().ApplyDriveOperation(ctx, owner, "Storage", 3, uuid.New(), "delete", "delete fixture", TreeOperation{Action: "delete", EntryIDs: []string{entryID}}, nil); err != nil {
		t.Fatal(err)
	}
	if page, err := open().ListDriveEntries(ctx, owner, "Storage", "", "", 1, 50); err != nil || page.Total != 0 {
		t.Fatalf("drive delete state: %+v %v", page, err)
	}
	history, err = open().DriveHistory(ctx, owner, "Storage", 1, 10)
	if err != nil || history.Total != 4 || len(history.Items) != 4 {
		t.Fatalf("delete should append one operation: %+v %v", history, err)
	}
	deleteID := history.Items[0].ID
	if _, err := open().RestoreDriveEntries(ctx, owner, "Storage", 4, uuid.New(), deleteID, "before", []string{entryID}, "", false, "restore after delete"); err != nil {
		t.Fatal(err)
	}
	if page, err := open().ListDriveEntries(ctx, owner, "Storage", "", "", 1, 50); err != nil || page.Total != 1 || page.Items[0].FileID != file.ID {
		t.Fatalf("delete snapshot restore: %+v %v", page, err)
	}
	again := open()
	if _, err := again.AuthorizeDownload(uuid.New(), files[2].ID); err != ErrForbidden {
		t.Fatal("userdata owner bypass")
	}
	if _, err := again.AuthorizeDownload(uuid.Nil, files[1].ID); err != ErrForbidden {
		t.Fatal("anonymous asset access")
	}
	if raw, err := open().Get(ctx, file.ID); err != nil || raw != "v1" {
		t.Fatalf("delete/restoration lost immutable content: %q %v", raw, err)
	}
	if _, err := st.DB.ExecContext(ctx, `DELETE FROM storage.files WHERE id=$1`, files[0].ID); err == nil {
		t.Fatal("physical file deletion allowed")
	}
}
