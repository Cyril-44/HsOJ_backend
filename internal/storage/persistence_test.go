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
	err = st.SyncAuthUsers(ctx, []store.AuthUserRow{{ID: owner.String(), Email: owner.String() + "@example.com", DisplayName: owner.String(), PreferredLocale: "en-US", Role: "user", IsActive: true, PasswordHash: "test"}})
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
		if file.ObjectKey != string(category)+"/"+file.ID {
			t.Fatal("wrong object key")
		}
		if _, err := s.client.StatObject(ctx, bucket, file.ObjectKey, minio.StatObjectOptions{}); err != nil {
			t.Fatalf("object missing: %v", err)
		}
		files = append(files, *file)
	}
	if _, err := s.SetDownloadPolicy(ctx, owner, files[0].ID, true, "release"); err != nil {
		t.Fatal(err)
	}
	node, err := s.Upload(ctx, owner, "history.txt", "text/plain", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewVersion(ctx, owner, node.ID, "text/plain", "v2"); err != nil {
		t.Fatal(err)
	}
	restarted := open()
	for _, file := range files {
		record, err := restarted.AuthorizeDownload(owner, file.ID)
		if err != nil {
			t.Fatal(err)
		}
		if record.Category != file.Category || record.OwnerID != owner {
			t.Fatal("metadata lost at restart")
		}
		raw, err := restarted.Get(ctx, file.ID)
		if err != nil || raw != "bytes-"+string(file.Category) {
			t.Fatalf("content lost: %q %v", raw, err)
		}
	}
	nodes, err := restarted.Nodes(owner)
	if err != nil || len(nodes) != 1 || nodes[0].Version != 2 {
		t.Fatalf("drive lost: %+v %v", nodes, err)
	}
	restored, err := restarted.RestoreVersion(ctx, owner, uuid.MustParse(node.ID), 1)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Version != 3 {
		t.Fatal("restore rewrote history")
	}
	if raw, err := restarted.Get(ctx, restored.FileID); err != nil || raw != "v1" {
		t.Fatalf("restore bytes: %q %v", raw, err)
	}
	if _, err := restarted.SetDownloadPolicy(ctx, owner, files[0].ID, false, "withdraw"); err != nil {
		t.Fatal(err)
	}
	again := open()
	if _, err := again.AuthorizeDownload(owner, files[0].ID); err != ErrForbidden {
		t.Fatalf("revocation lost: %v", err)
	}
	history, err := again.DownloadPolicies(files[0].ID)
	if err != nil || len(history) != 2 || history[0].Allowed != true || history[1].Allowed != false {
		t.Fatalf("history lost: %+v %v", history, err)
	}
	if _, err := again.AuthorizeDownload(uuid.New(), files[2].ID); err != ErrForbidden {
		t.Fatal("userdata owner bypass")
	}
	if _, err := again.AuthorizeDownload(uuid.Nil, files[1].ID); err != ErrForbidden {
		t.Fatal("anonymous asset access")
	}
	if err := again.Delete(ctx, owner, uuid.MustParse(node.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := open().AuthorizeDownload(owner, restored.FileID); err != ErrNotFound {
		t.Fatalf("delete lost: %v", err)
	}
}
