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

func TestProblemUploadReceiptRebasesStaleManifestAndReportsPredecessor(t *testing.T) {
	ctx := context.Background()
	owner := uuid.New()
	s, _ := New("", "", "", "", false, nil)
	slug := "rebase-files"
	p := wireProblemWorkspace(t, s, nil, owner, slug)
	prepare := func(name string) FileRecord {
		f, err := s.PrepareProblemFile(ctx, owner, slug, name, name, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		return *f
	}
	first := &ProblemWriteReceipt{ExpectedRevision: 1}
	if err := s.CommitProblemFiles(WithProblemWrite(ctx, first), owner, slug, uuid.New(), "upload", "first", []FileRecord{prepare("a.txt")}, nil); err != nil {
		t.Fatal(err)
	}
	if first.Version != 2 || first.BaseVersion != 1 {
		t.Fatalf("first receipt predecessor: %+v", first)
	}
	second := &ProblemWriteReceipt{ExpectedRevision: 1, AllowRebase: true}
	if err := s.CommitProblemFiles(WithProblemWrite(ctx, second), owner, slug, uuid.New(), "upload", "stale upload", []FileRecord{prepare("b.txt")}, nil); err != nil {
		t.Fatalf("stale upload should rebase: %v", err)
	}
	if second.Version != 3 || second.BaseVersion != 2 {
		t.Fatalf("rebased receipt predecessor: %+v", second)
	}
	if got := s.ProblemFiles(slug); len(got) != 2 {
		t.Fatalf("rebased manifest lost unrelated file: %+v", got)
	}
	importReceipt := &ProblemWriteReceipt{ExpectedRevision: 1, AllowRebase: true}
	if err := s.CommitProblemFiles(WithProblemWrite(ctx, importReceipt), owner, slug, uuid.New(), "import", "stale external link", []FileRecord{prepare("linked.txt")}, nil); err != nil {
		t.Fatalf("stale import should rebase: %v", err)
	}
	if importReceipt.Version != 4 || importReceipt.BaseVersion != 3 {
		t.Fatalf("rebased import receipt predecessor: %+v", importReceipt)
	}
	strict := &ProblemWriteReceipt{ExpectedRevision: 1}
	if err := s.CommitProblemFiles(WithProblemWrite(ctx, strict), owner, slug, uuid.New(), "extract", "strict stale", []FileRecord{prepare("c.txt")}, nil); !errors.Is(err, ErrEditorRevisionConflict) {
		t.Fatalf("stale non-upload operation should remain strict, got %v", err)
	}
	if _, err := p.Editor(owner, slug); err != nil {
		t.Fatal(err)
	}
}

func TestProblemUploadReceiptRejectsStaleReplayOfChangedPath(t *testing.T) {
	ctx := context.Background()
	owner := uuid.New()
	s, _ := New("", "", "", "", false, nil)
	slug := "replay-files"
	wireProblemWorkspace(t, s, nil, owner, slug)
	prepare := func(name, contents string) FileRecord {
		f, err := s.PrepareProblemFile(ctx, owner, slug, name, contents, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		return *f
	}

	original := prepare("same.txt", "original")
	replay := &ProblemWriteReceipt{ExpectedRevision: 1}
	operation := uuid.New()
	if err := s.CommitProblemFiles(WithProblemWrite(ctx, replay), owner, slug, operation, "upload", "multipart chunk", []FileRecord{original}, nil); err != nil {
		t.Fatal(err)
	}
	staleVersion := replay.BaseVersion
	if err := s.CommitProblemFiles(ctx, owner, slug, uuid.New(), "upload", "collaborator replacement", []FileRecord{prepare("same.txt", "newer")}, nil); err != nil {
		t.Fatal(err)
	}
	staleReplay := &ProblemWriteReceipt{ExpectedRevision: staleVersion, AllowRebase: true}
	if err := s.CommitProblemFiles(WithProblemWrite(ctx, staleReplay), owner, slug, operation, "upload", "replayed multipart chunk", []FileRecord{prepare("same.txt", "original")}, nil); !errors.Is(err, ErrEditorRevisionConflict) {
		t.Fatalf("stale replay should not overwrite a newer same-path file, got %v", err)
	}

	// A later chunk under the same operation may still add a distinct path
	// after an intervening write.
	disjointOperation := uuid.New()
	chunkReceipt := &ProblemWriteReceipt{ExpectedRevision: replay.Version + 1}
	if err := s.CommitProblemFiles(WithProblemWrite(ctx, chunkReceipt), owner, slug, disjointOperation, "upload", "first chunk", []FileRecord{prepare("chunk-a.txt", "a")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitProblemFiles(ctx, owner, slug, uuid.New(), "upload", "intervening write", []FileRecord{prepare("other.txt", "other")}, nil); err != nil {
		t.Fatal(err)
	}
	disjoint := &ProblemWriteReceipt{ExpectedRevision: chunkReceipt.Version, AllowRebase: true}
	if err := s.CommitProblemFiles(WithProblemWrite(ctx, disjoint), owner, slug, disjointOperation, "upload", "second chunk", []FileRecord{prepare("chunk-b.txt", "b")}, nil); err != nil {
		t.Fatalf("disjoint same-operation chunk should rebase: %v", err)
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
	// Model two API instances whose uploads both began at the same editor
	// version. The second must rebase its additions after the first commits.
	s2 := open()
	s2.SetProblemFileRevisionHook(p.RecordFileRevision)
	head, err := p.Editor(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	makeFile := func(service *Service, name string) FileRecord {
		f, err := service.PrepareProblemFile(context.Background(), owner, slug, name, name, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		return *f
	}
	firstReceipt := &ProblemWriteReceipt{ExpectedRevision: head.Version}
	if err := s.CommitProblemFiles(WithProblemWrite(context.Background(), firstReceipt), owner, slug, uuid.New(), "upload", "first SQL upload", []FileRecord{makeFile(s, "sql-a.in")}, nil); err != nil {
		t.Fatal(err)
	}
	staleReceipt := &ProblemWriteReceipt{ExpectedRevision: head.Version, AllowRebase: true}
	if err := s2.CommitProblemFiles(WithProblemWrite(context.Background(), staleReceipt), owner, slug, uuid.New(), "upload", "rebased SQL upload", []FileRecord{makeFile(s2, "sql-b.in")}, nil); err != nil {
		t.Fatalf("cross-instance stale upload should rebase: %v", err)
	}
	if staleReceipt.Version != head.Version+2 || staleReceipt.BaseVersion != staleReceipt.Version-1 {
		t.Fatalf("rebased SQL receipt did not report actual predecessor: %+v", staleReceipt)
	}
	futureReceipt := &ProblemWriteReceipt{ExpectedRevision: staleReceipt.Version + 1, AllowRebase: true}
	if err := s2.CommitProblemFiles(WithProblemWrite(context.Background(), futureReceipt), owner, slug, uuid.New(), "upload", "future SQL upload", []FileRecord{makeFile(s2, "sql-future.in")}, nil); !errors.Is(err, ErrEditorRevisionConflict) {
		t.Fatalf("future expected revision should conflict: %v", err)
	}
	if len(open().ProblemFiles(slug)) != 10 {
		t.Fatal("cross-instance rebase lost file additions")
	}
}

func TestLiveProblemFileHistoryIdentitySurvivesSlugReuse(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	owner := uuid.New()
	if _, err := db.DB.Exec(`INSERT INTO auth.users(id,email,password_hash)VALUES($1,$2,'fixture')`, owner, owner.String()+"@file-identity.example"); err != nil {
		t.Fatal(err)
	}
	endpoint := s3Fixture(t)
	open := func() *Service {
		s, err := New(endpoint, "fixture", "fixture", "file-identity", false, db.DB)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	slug, renamed := "reuse-"+uuid.NewString(), "renamed-"+uuid.NewString()
	p := wireProblemWorkspace(t, s, db.DB, owner, slug)
	oldOperation := uuid.New()
	oldFile, err := s.PrepareProblemFile(context.Background(), owner, slug, "old.txt", "old", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CommitProblemFiles(context.Background(), owner, slug, oldOperation, "upload", "old owner", []FileRecord{*oldFile}, nil); err != nil {
		t.Fatal(err)
	}
	oldHistory, err := p.History(owner, slug, "files", 1, 10)
	if err != nil || len(oldHistory.Items) != 1 {
		t.Fatalf("load old history: %+v %v", oldHistory, err)
	}
	var oldProblemID uuid.UUID
	if err := db.DB.QueryRow(`SELECT id FROM problem.problems WHERE slug=$1`, slug).Scan(&oldProblemID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec(`UPDATE problem.problems SET slug=$2 WHERE id=$1`, oldProblemID, renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec(`UPDATE storage.files SET problem_slug=$2 WHERE problem_slug=$1 AND category='problem_file'`, slug, renamed); err != nil {
		t.Fatal(err)
	}
	newProblem, err := p.CreateProblem(owner, problem.ProblemInput{Slug: slug, TypeCode: "traditional", Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Reused"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	newOperation := oldOperation // The operation UUID is scoped to problem identity.
	newFile, err := s.PrepareProblemFile(context.Background(), owner, slug, "new.txt", "new", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CommitProblemFiles(context.Background(), owner, slug, newOperation, "upload", "new owner", []FileRecord{*newFile}, nil); err != nil {
		t.Fatalf("reused slug should not collide with old operation/revision: %v", err)
	}
	var newManifest uuid.UUID
	if err := db.DB.QueryRow(`SELECT file_manifest_id FROM problem.revisions WHERE problem_id=$1 AND revision_no=2`, newProblem.ID).Scan(&newManifest); err != nil {
		t.Fatal(err)
	}
	oldAtRenamed, err := s.ProblemFilesAt(context.Background(), renamed, oldHistory.Items[0].FileManifestID)
	if err != nil || len(oldAtRenamed) != 1 || oldAtRenamed[0].ID != oldFile.ID {
		t.Fatalf("renamed owner history was not preserved: %+v %v", oldAtRenamed, err)
	}
	wrongOwner, err := s.ProblemFilesAt(context.Background(), slug, oldHistory.Items[0].FileManifestID)
	if err != nil || len(wrongOwner) != 0 {
		t.Fatalf("reused slug exposed old owner's manifest: %+v %v", wrongOwner, err)
	}
	if _, err := s.ProblemFileOperationChanges(context.Background(), slug, oldOperation, oldHistory.Items[0].FileManifestID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reused slug found old owner's operation: %v", err)
	}
	newAtSlug, err := s.ProblemFilesAt(context.Background(), slug, newManifest)
	if err != nil || len(newAtSlug) != 1 || newAtSlug[0].ID != newFile.ID {
		t.Fatalf("new owner history was not isolated: %+v %v", newAtSlug, err)
	}
}
