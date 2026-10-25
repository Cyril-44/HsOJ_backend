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
	again := open()
	if _, err := again.AuthorizeDownload(uuid.New(), files[2].ID); err != ErrForbidden {
		t.Fatal("userdata owner bypass")
	}
	if _, err := again.AuthorizeDownload(uuid.Nil, files[1].ID); err != ErrForbidden {
		t.Fatal("anonymous asset access")
	}
	if err := again.Delete(ctx, owner, uuid.MustParse(node.ID)); err != nil {
		t.Fatal(err)
	}
	nodes, err = open().Nodes(owner)
	if err != nil || len(nodes) != 1 || nodes[0].DeletedAt == nil {
		t.Fatalf("node delete lost: %+v %v", nodes, err)
	}
	if raw, err := open().Get(ctx, restored.FileID); err != nil || raw != "v1" {
		t.Fatalf("delete destroyed historical content: %q %v", raw, err)
	}
	if _, err := open().RestoreVersion(ctx, owner, uuid.MustParse(node.ID), 2); err != nil {
		t.Fatalf("restore after delete: %v", err)
	}
	problemFile, err := s.PutNamed(ctx, ProblemFile, owner, "history-problem", "cases/1.in", "original", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	original, err := s.ProblemFileHistory(ctx, "history-problem", 0, 10)
	if err != nil || len(original.Items) != 1 {
		t.Fatalf("initial history: %+v %v", original, err)
	}
	if err := s.DeleteProblemFiles(ctx, owner, "history-problem", []string{problemFile.ID}, "hide file", nil); err != nil {
		t.Fatal(err)
	}
	if len(open().ProblemFiles("history-problem")) != 0 {
		t.Fatal("deleted file still listed")
	}
	// Historical objects stay readable by pinned testdata and judges.
	if raw, err := open().Get(ctx, problemFile.ID); err != nil || raw != "original" {
		t.Fatalf("historical bytes lost: %q %v", raw, err)
	}
	if err := open().MoveProblemFiles(ctx, owner, "history-problem", []FileMove{{FileID: problemFile.ID, Path: "renamed/old.in"}}, "move", nil); err == nil {
		t.Fatal("hidden entry was moved")
	}
	history, err := open().ProblemFileHistory(ctx, "history-problem", 0, 10)
	if err != nil || len(history.Items) != 2 {
		t.Fatalf("history lost: %+v %v", history, err)
	}
	if err := open().RestoreProblemFiles(ctx, owner, "history-problem", original.Items[0].ID, history.CurrentRevision, "restore", nil); err != nil {
		t.Fatal(err)
	}
	if err := open().MoveProblemFiles(ctx, owner, "history-problem", []FileMove{{FileID: problemFile.ID, Path: "renamed/old.in"}}, "move", nil); err != nil {
		t.Fatal(err)
	}
	history, err = open().ProblemFileHistory(ctx, "history-problem", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := open().RestoreProblemFiles(ctx, owner, "history-problem", original.Items[0].ID, history.CurrentRevision, "restore path", nil); err != nil {
		t.Fatal(err)
	}
	filesNow := open().ProblemFiles("history-problem")
	if len(filesNow) != 1 || filesNow[0].Path != "cases/1.in" {
		t.Fatalf("path restore failed: %+v", filesNow)
	}
	if _, err := st.DB.ExecContext(ctx, `DELETE FROM storage.files WHERE id=$1`, problemFile.ID); err == nil {
		t.Fatal("physical file deletion allowed")
	}
}
