package storage

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

func TestWholeProblemFileHistory(t *testing.T) {
	ctx := context.Background()
	owner := uuid.New()
	s, _ := New("", "", "", "", false, nil)
	slug := "whole-files"
	operation := uuid.New()
	prepare := func(name, content string) FileRecord {
		t.Helper()
		f, err := s.PrepareProblemFile(ctx, owner, slug, name, content, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		return *f
	}
	first := prepare("cases/1.in", "old")
	second := prepare("cases/2.in", "second")
	if err := s.CommitProblemFiles(ctx, owner, slug, operation, "upload", "batch", []FileRecord{first, second}, nil); err != nil {
		t.Fatal(err)
	}
	third := prepare("cases/3.in", "third")
	if err := s.CommitProblemFiles(ctx, owner, slug, operation, "upload", "batch", []FileRecord{third}, nil); err != nil {
		t.Fatal(err)
	}
	history, err := s.ProblemFileHistory(ctx, slug, 0, 30)
	if err != nil || len(history.Items) != 1 || history.Items[0].ChangeCount != 3 || history.Items[0].FirstRevision != 1 || history.Items[0].Revision != 2 {
		t.Fatalf("chunks not grouped: %+v %v", history, err)
	}
	detail, err := s.ProblemFileHistoryDetail(ctx, slug, operation)
	if err != nil || len(detail.Files) != 3 || len(detail.Changes) != 3 {
		t.Fatalf("whole snapshot: %+v %v", detail, err)
	}
	if _, err := s.ProblemFileHistoryDetail(ctx, "another-problem", operation); !errors.Is(err, ErrNotFound) {
		t.Fatal("cross-problem history exposed")
	}
	if err := s.CommitProblemFiles(ctx, uuid.New(), slug, operation, "upload", "reused", []FileRecord{prepare("foreign", "bytes")}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatal("foreign actor reused operation")
	}
	replacement := prepare(first.Path, "new")
	if err := s.CommitProblemFiles(ctx, owner, slug, uuid.New(), "upload", "replace", []FileRecord{replacement}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveProblemFiles(ctx, owner, slug, []FileMove{{FileID: replacement.ID, Path: "renamed/1.in"}, {FileID: second.ID, Path: "renamed/2.in"}}, "directory move", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveProblemFiles(ctx, owner, slug, []FileMove{{FileID: replacement.ID, Path: "cases/3.in"}}, "collision", nil); !errors.Is(err, ErrHistoryConflict) {
		t.Fatal("occupied target replaced without confirmation")
	}
	if err := s.DeleteProblemFiles(ctx, owner, slug, []string{replacement.ID, second.ID}, "batch delete", nil); err != nil {
		t.Fatal(err)
	}
	history, err = s.ProblemFileHistory(ctx, slug, 0, 2)
	if err != nil || len(history.Items) != 2 || history.NextCursor == 0 || history.Items[0].ChangeCount != 2 || history.CurrentRevision != 5 {
		t.Fatalf("history pagination: %+v %v", history, err)
	}
	page, err := s.ProblemFileHistory(ctx, slug, history.NextCursor, 2)
	if err != nil || len(page.Items) != 2 || page.Items[1].ID != operation {
		t.Fatalf("earlier operations: %+v %v", page, err)
	}
	if err := s.RestoreProblemFiles(ctx, owner, slug, operation, history.CurrentRevision-1, "stale", nil); !errors.Is(err, ErrHistoryConflict) {
		t.Fatal("stale restore overwrote newer files")
	}
	if err := s.RestoreProblemFiles(ctx, owner, slug, operation, history.CurrentRevision, "restore batch", nil); err != nil {
		t.Fatal(err)
	}
	files := s.ProblemFiles(slug)
	if len(files) != 3 || files[0].ID != first.ID || files[0].Path != "cases/1.in" {
		t.Fatalf("whole restore: %+v", files)
	}
	for _, f := range []FileRecord{first, replacement, second, third} {
		if _, err := s.Get(ctx, f.ID); err != nil {
			t.Fatalf("history object no longer readable: %v", err)
		}
	}
	after, _ := s.ProblemFileHistory(ctx, slug, 0, 30)
	if len(after.Items) != 5 || after.Items[0].Action != "restore" || after.Items[0].RestoredFrom == nil || *after.Items[0].RestoredFrom != operation {
		t.Fatalf("restore rewrote history: %+v", after)
	}
}

func TestLiveWholeProblemFileConcurrentSnapshots(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	st, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	ctx := context.Background()
	owner := uuid.New()
	slug := "whole-" + uuid.NewString()
	if _, err = st.DB.Exec(`INSERT INTO auth.users(id,email,password_hash) VALUES($1,$2,'fixture')`, owner, owner.String()+"@file-history.local"); err != nil {
		t.Fatal(err)
	}
	endpoint := s3Fixture(t)
	open := func() *Service {
		s, err := New(endpoint, "fixture", "fixture", "file-history", false, st.DB)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	var wg sync.WaitGroup
	failures := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.PutNamed(ctx, ProblemFile, owner, slug, uuid.NewString()+".in", "bytes", "text/plain")
			failures <- err
		}()
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	history, err := open().ProblemFileHistory(ctx, slug, 0, 30)
	if err != nil || history.CurrentRevision != 8 || len(history.Items) != 8 || len(open().ProblemFiles(slug)) != 8 {
		t.Fatalf("concurrent snapshots lost files: %+v %v", history, err)
	}
	for i, e := range history.Items {
		if e.Revision != int64(8-i) || e.FileCount != 8-i {
			t.Fatalf("invalid sequence: %+v", history)
		}
	}
	detail, err := open().ProblemFileHistoryDetail(ctx, slug, history.Items[7].ID)
	if err != nil || len(detail.Files) != 1 {
		t.Fatalf("first immutable snapshot: %+v %v", detail, err)
	}
	if err := open().RestoreProblemFiles(ctx, owner, slug, detail.Entry.ID, 8, "restore first", nil); err != nil {
		t.Fatal(err)
	}
	if len(open().ProblemFiles(slug)) != 1 {
		t.Fatal("restore did not replace whole file space")
	}
	for _, query := range []string{`UPDATE storage.problem_file_revisions SET reason='changed' WHERE problem_slug=$1`, `DELETE FROM storage.problem_file_revisions WHERE problem_slug=$1`, `UPDATE storage.problem_file_entries SET path='changed' WHERE revision_id IN(SELECT id FROM storage.problem_file_revisions WHERE problem_slug=$1)`} {
		if _, err := st.DB.Exec(query, slug); err == nil {
			t.Fatal("immutable snapshot was mutable")
		}
	}
}
