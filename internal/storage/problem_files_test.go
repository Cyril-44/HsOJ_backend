package storage

import (
	"context"
	"database/sql"
	"errors"
	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/store"
	"os"
	"sync"
	"testing"
)

func wireProblemWorkspace(t *testing.T, s *Service, db *sql.DB, owner uuid.UUID, slug string) *problem.Service {
	t.Helper()
	p := problem.NewService()
	if db != nil {
		if err := p.UseDatabase(db); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Editor(owner, slug); errors.Is(err, problem.ErrNotFound) {
		if _, err := p.CreateProblem(owner, problem.ProblemInput{Slug: slug, TypeCode: "traditional", Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Files"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144}); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	s.SetProblemFileRevisionHook(p.RecordFileRevision)
	if db == nil {
		s.SetProblemFileHeadReader(p.CurrentFileManifest)
	}
	return p
}

func TestWholeProblemFileHistory(t *testing.T) {
	ctx := context.Background()
	owner := uuid.New()
	s, _ := New("", "", "", "", false, nil)
	slug := "whole-files"
	p := wireProblemWorkspace(t, s, nil, owner, slug)
	prepare := func(name string) FileRecord {
		f, err := s.PrepareProblemFile(ctx, owner, slug, name, "immutable", "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		return *f
	}
	first, second, third := prepare("1.in"), prepare("2.in"), prepare("3.in")
	operation := uuid.New()
	for _, files := range [][]FileRecord{{first, second}, {third}} {
		if err := s.CommitProblemFiles(ctx, owner, slug, operation, "upload", "batch", files, nil); err != nil {
			t.Fatal(err)
		}
	}
	history, err := p.History(owner, slug, "files", 1, 20)
	if err != nil || history.Total != 1 {
		t.Fatal("chunks split", err)
	}
	original := history.Items[0]
	files, err := s.ProblemFilesAt(ctx, slug, original.FileManifestID)
	if err != nil || len(files) != 3 {
		t.Fatal("manifest lost", err)
	}
	if err := s.CommitProblemFiles(ctx, uuid.New(), slug, operation, "upload", "foreign", []FileRecord{prepare("foreign")}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatal("foreign operation reused", err)
	}
	if err := s.MoveProblemFiles(ctx, owner, slug, []FileMove{{FileID: first.ID, Path: "2.in"}}, "collision", nil); !errors.Is(err, ErrHistoryConflict) {
		t.Fatal("occupied destination accepted", err)
	}
	if err := s.DeleteProblemFiles(ctx, owner, slug, []string{first.ID, second.ID}, "batch delete", nil); err != nil {
		t.Fatal(err)
	}
	editor, _ := p.Editor(owner, slug)
	if _, err := p.RestoreEditor(owner, slug, original.ID, editor.Version-1, []string{"files"}, "stale"); !errors.Is(err, problem.ErrRevisionConflict) {
		t.Fatal("stale restore accepted")
	}
	if _, err := p.RestoreEditor(owner, slug, original.ID, editor.Version, []string{"files"}, "restore files"); err != nil {
		t.Fatal(err)
	}
	if len(s.ProblemFiles(slug)) != 3 {
		t.Fatal("restore did not select historical manifest")
	}
	for _, file := range files {
		if bytes, err := s.Get(ctx, file.ID); err != nil || bytes != "immutable" {
			t.Fatal("historical bytes lost")
		}
	}
	if history, err := p.History(owner, slug, "files", 1, 20); err != nil || history.Total != 3 {
		t.Fatal("restore rewrote history")
	}
}

func TestLiveWholeProblemFileConcurrentSnapshots(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	owner, slug := uuid.New(), "whole-"+uuid.NewString()
	if _, err := db.DB.Exec(`INSERT INTO auth.users(id,email,password_hash)VALUES($1,$2,'fixture')`, owner, owner.String()+"@files.example"); err != nil {
		t.Fatal(err)
	}
	endpoint := s3Fixture(t)
	open := func() *Service {
		s, err := New(endpoint, "fixture", "fixture", "file-history", false, db.DB)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	p := wireProblemWorkspace(t, s, db.DB, owner, slug)
	var wg sync.WaitGroup
	failures := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			_, err := s.PutNamed(context.Background(), ProblemFile, owner, slug, uuid.NewString()+".in", "bytes", "text/plain")
			failures <- err
		})
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	history, err := p.History(owner, slug, "files", 1, 30)
	if err != nil || history.Total != 8 || len(open().ProblemFiles(slug)) != 8 {
		t.Fatal("concurrent manifests lost files", err)
	}
	if editor, err := p.Editor(owner, slug); err != nil || editor.Version != 9 {
		t.Fatal("global head lost operations", err)
	}
}
