package storage

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"hsoj/internal/store"
)

const sqlDriveTestDatabase = "hsoj_drive_api"

type sqlDriveFixture struct {
	t       *testing.T
	ctx     context.Context
	db      *sql.DB
	service *Service
	owner   uuid.UUID
	name    string
	open    func() *Service
}

func newSQLDriveFixture(t *testing.T) *sqlDriveFixture {
	t.Helper()
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated LIVE_DATABASE_URL required")
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse LIVE_DATABASE_URL: %v", err)
	}
	databaseName := strings.TrimPrefix(parsed.Path, "/")
	allowedDatabase := databaseName == sqlDriveTestDatabase || databaseName == "hsoj_drive_problem" || databaseName == "hsoj_drive_review" || strings.HasPrefix(databaseName, "hsoj_ci_")
	if (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || !allowedDatabase {
		t.Fatalf("refusing SQL drive test against non-isolated DSN; database %q is not an allowed isolated test database", databaseName)
	}

	st, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("open isolated database: %v", err)
	}
	t.Cleanup(func() { _ = st.DB.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	var connectedDatabase string
	if err := st.DB.QueryRowContext(ctx, `SELECT current_database()`).Scan(&connectedDatabase); err != nil {
		t.Fatalf("check isolated database: %v", err)
	}
	if connectedDatabase != databaseName {
		t.Fatalf("connected to database %q instead of requested test database %q", connectedDatabase, databaseName)
	}

	owner := uuid.New()
	if _, err := st.DB.ExecContext(ctx, `INSERT INTO auth.users(id,email,password_hash,display_name) VALUES($1,$2,'fixture',$3)`, owner, owner.String()+"@example.com", "Drive SQL "+owner.String()[:8]); err != nil {
		t.Fatalf("insert random drive owner: %v", err)
	}
	endpoint := s3Fixture(t)
	bucket := "drive-sql-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	open := func() *Service {
		s, err := New(endpoint, "fixture-access", "fixture-secret", bucket, false, st.DB)
		if err != nil {
			t.Fatalf("open storage service: %v", err)
		}
		return s
	}
	service := open()
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		for object := range service.client.ListObjects(cleanupCtx, bucket, minio.ListObjectsOptions{Recursive: true}) {
			if object.Err != nil {
				t.Errorf("list fixture objects during cleanup: %v", object.Err)
				continue
			}
			if err := service.client.RemoveObject(cleanupCtx, bucket, object.Key, minio.RemoveObjectOptions{}); err != nil {
				t.Errorf("remove fixture object: %v", err)
			}
		}
		_ = service.client.RemoveBucket(cleanupCtx, bucket)
	})
	return &sqlDriveFixture{t: t, ctx: ctx, db: st.DB, service: service, owner: owner, name: "Drive SQL Fixture", open: open}
}

func (f *sqlDriveFixture) addOwner() uuid.UUID {
	f.t.Helper()
	owner := uuid.New()
	if _, err := f.db.ExecContext(f.ctx, `INSERT INTO auth.users(id,email,password_hash,display_name) VALUES($1,$2,'fixture',$3)`, owner, owner.String()+"@example.com", "Drive SQL other "+owner.String()[:8]); err != nil {
		f.t.Fatalf("insert second random drive owner: %v", err)
	}
	return owner
}

func (f *sqlDriveFixture) upload(owner uuid.UUID, displayName, name, content string) (TreeEntry, DriveMutationResult) {
	f.t.Helper()
	record, err := f.service.PrepareUserData(f.ctx, owner, name, content, "text/plain")
	if err != nil {
		f.t.Fatalf("stage %q: %v", name, err)
	}
	entry := treeEntryForDriveRecord(record, name)
	result, err := f.service.ApplyDriveOperation(f.ctx, owner, displayName, currentDriveRevisionFor(f, owner, displayName), uuid.New(), "upload", "SQL drive fixture upload", TreeOperation{
		Action: "upload", Additions: []TreeEntry{entry},
	}, []FileRecord{*record})
	if err != nil {
		f.t.Fatalf("upload %q: %v", name, err)
	}
	directory := path.Dir(name)
	if directory == "." {
		directory = ""
	}
	page, err := f.service.ListDriveEntries(f.ctx, owner, displayName, directory, "", 1, 100)
	if err != nil {
		f.t.Fatalf("read uploaded entry %q: %v", name, err)
	}
	return driveEntryByPath(f.t, page, name), result
}

func currentDriveRevision(f *sqlDriveFixture) int64 {
	f.t.Helper()
	return currentDriveRevisionFor(f, f.owner, f.name)
}

func currentDriveRevisionFor(f *sqlDriveFixture, owner uuid.UUID, displayName string) int64 {
	f.t.Helper()
	page, err := f.service.ListDriveEntries(f.ctx, owner, displayName, "", "", 1, 100)
	if err != nil {
		f.t.Fatalf("read drive head: %v", err)
	}
	return page.Revision
}

func treeEntryForDriveRecord(record *FileRecord, name string) TreeEntry {
	return TreeEntry{
		ID: record.ID, Path: name, Name: path.Base(name), Kind: TreeFile,
		FileID: record.ID, Size: record.Size, CreatedAt: record.CreatedAt,
		ContentType: record.ContentType, Checksum: record.Checksum,
	}
}

func driveEntryByPath(t *testing.T, page DriveEntriesPage, name string) TreeEntry {
	t.Helper()
	for _, entry := range page.Items {
		if entry.Path == name {
			return entry
		}
	}
	t.Fatalf("entry %q not found in %+v", name, page.Items)
	return TreeEntry{}
}

func TestSQLDriveTreeOperationsAndAtomicity(t *testing.T) {
	f := newSQLDriveFixture(t)
	alphaA, _ := f.upload(f.owner, f.name, "alpha/a.txt", "alpha A")
	f.upload(f.owner, f.name, "alpha/b.txt", "alpha B")
	f.upload(f.owner, f.name, "z.txt", "root Z")

	root, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "", "", 1, 1)
	if err != nil || root.Total != 2 || len(root.Items) != 1 || root.Items[0].Kind != TreeDirectory {
		t.Fatalf("SQL root folder-first page: page=%+v err=%v", root, err)
	}
	alphaFolder := root.Items[0]
	rootSearch, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "", "z", 1, 10)
	if err != nil || rootSearch.Total != 1 || len(rootSearch.Items) != 1 || rootSearch.Items[0].Path != "z.txt" {
		t.Fatalf("SQL root search: page=%+v err=%v", rootSearch, err)
	}
	alphaPage1, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "alpha", "", 1, 1)
	if err != nil || alphaPage1.Total != 2 || len(alphaPage1.Items) != 1 {
		t.Fatalf("SQL directory page 1: page=%+v err=%v", alphaPage1, err)
	}
	alphaPage2, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "alpha", "", 2, 1)
	if err != nil || alphaPage2.Total != 2 || len(alphaPage2.Items) != 1 || alphaPage1.Items[0].ID == alphaPage2.Items[0].ID {
		t.Fatalf("SQL directory page 2: page=%+v err=%v", alphaPage2, err)
	}
	alphaSearch, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "alpha", "b.", 1, 10)
	if err != nil || alphaSearch.Total != 1 || len(alphaSearch.Items) != 1 || alphaSearch.Items[0].Path != "alpha/b.txt" {
		t.Fatalf("SQL child search: page=%+v err=%v", alphaSearch, err)
	}

	beforeMkdir, _ := f.service.DriveHistory(f.ctx, f.owner, f.name, 1, 100)
	mkdir, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, root.Revision, uuid.New(), "mkdir", "make copy folder", TreeOperation{Action: "mkdir", Name: "copies"}, nil)
	if err != nil || mkdir.Revision != root.Revision+1 {
		t.Fatalf("mkdir: result=%+v err=%v", mkdir, err)
	}
	stale, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, root.Revision, uuid.New(), "mkdir", "stale write", TreeOperation{Action: "mkdir", Name: "stale"}, nil)
	if !errors.Is(err, ErrDriveRevisionConflict) {
		t.Fatalf("stale revision should conflict, result=%+v err=%v", stale, err)
	}
	afterStale, err := f.service.DriveHistory(f.ctx, f.owner, f.name, 1, 100)
	if err != nil || afterStale.Total != beforeMkdir.Total+1 {
		t.Fatalf("stale conflict must not append history: before=%d after=%+v err=%v", beforeMkdir.Total, afterStale, err)
	}
	rootAfterMkdir, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "", "", 1, 100)
	if err != nil || driveEntryByPath(t, rootAfterMkdir, "alpha").ID != alphaFolder.ID {
		t.Fatalf("folder identity changed after drive operation: page=%+v err=%v", rootAfterMkdir, err)
	}
	copies := driveEntryByPath(t, rootAfterMkdir, "copies")
	copyResult, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, rootAfterMkdir.Revision, uuid.New(), "copy", "copy file", TreeOperation{Action: "copy", EntryIDs: []string{alphaA.ID}, DestinationPath: copies.Path}, nil)
	if err != nil {
		t.Fatalf("copy file: %v", err)
	}
	copyPage, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "copies", "", 1, 20)
	if err != nil || len(copyPage.Items) != 1 || copyPage.Items[0].ID == alphaA.ID || copyPage.Items[0].FileID != alphaA.FileID {
		t.Fatalf("copy must have a new entry identity and reuse its blob: result=%+v page=%+v err=%v", copyResult, copyPage, err)
	}
	copyEntry := copyPage.Items[0]
	renameOperation := uuid.New()
	renamed, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, copyPage.Revision, renameOperation, "rename", "rename copied file", TreeOperation{Action: "rename", EntryIDs: []string{copyEntry.ID}, Name: "renamed.txt"}, nil)
	if err != nil {
		t.Fatalf("rename copied file: %+v %v", renamed, err)
	}
	movePage, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "alpha", "", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	moveSource := driveEntryByPath(t, movePage, "alpha/b.txt")
	moved, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, movePage.Revision, uuid.New(), "move", "move original file", TreeOperation{Action: "move", EntryIDs: []string{moveSource.ID}, DestinationPath: "copies"}, nil)
	if err != nil {
		t.Fatalf("move file: %+v %v", moved, err)
	}
	movedPage, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "copies", "", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if got := driveEntryByPath(t, movedPage, "copies/b.txt"); got.ID != moveSource.ID || got.FileID != moveSource.FileID {
		t.Fatalf("move should retain entry/blob identity: got=%+v source=%+v", got, moveSource)
	}

	retryRecord, err := f.service.PrepareUserData(f.ctx, f.owner, "retry.txt", "retry payload", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	retryEntry := treeEntryForDriveRecord(retryRecord, "retry.txt")
	retryID := uuid.New()
	head := currentDriveRevision(f)
	firstRetry, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, head, retryID, "upload", "idempotent upload", TreeOperation{Action: "upload", Additions: []TreeEntry{retryEntry}}, []FileRecord{*retryRecord})
	if err != nil {
		t.Fatalf("initial idempotent operation: %+v %v", firstRetry, err)
	}
	replay, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, head, retryID, "upload", "idempotent upload", TreeOperation{Action: "upload", Additions: []TreeEntry{retryEntry}}, []FileRecord{*retryRecord})
	if err != nil || replay.Revision != firstRetry.Revision {
		t.Fatalf("exact operation retry should return committed revision: first=%+v replay=%+v err=%v", firstRetry, replay, err)
	}
	changedRecord, err := f.service.PrepareUserData(f.ctx, f.owner, "retry-changed.txt", "changed payload", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	changed, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, head, retryID, "upload", "idempotent upload", TreeOperation{Action: "upload", Additions: []TreeEntry{treeEntryForDriveRecord(changedRecord, "retry-changed.txt")}}, []FileRecord{*changedRecord})
	if !errors.Is(err, ErrDriveOperationConflict) {
		t.Fatalf("changed operation payload should conflict: result=%+v err=%v", changed, err)
	}
	historyAfterRetry, err := f.service.DriveHistory(f.ctx, f.owner, f.name, 1, 100)
	if err != nil || historyAfterRetry.Total != int(firstRetry.Revision) {
		t.Fatalf("one exact retry should create only one history row: history=%+v err=%v", historyAfterRetry, err)
	}

	otherOwner := f.addOwner()
	foreignEntry, _ := f.upload(otherOwner, "Other drive", "foreign.txt", "foreign bytes")
	validMixedRecord, err := f.service.PrepareUserData(f.ctx, f.owner, "mixed/good.txt", "good", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	foreignMixed := foreignEntry
	foreignMixed.ID = uuid.NewString()
	foreignMixed.Path, foreignMixed.Name = "mixed/foreign.txt", "foreign.txt"
	missingID := uuid.NewString()
	missingMixed := TreeEntry{ID: uuid.NewString(), Path: "mixed/missing.txt", Name: "missing.txt", Kind: TreeFile, FileID: missingID, Size: 1, CreatedAt: time.Now().UTC(), ContentType: "text/plain"}
	validMixed := treeEntryForDriveRecord(validMixedRecord, "mixed/good.txt")
	headsBeforeMixed, err := f.service.DriveHistory(f.ctx, f.owner, f.name, 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, currentDriveRevision(f), uuid.New(), "upload", "mixed invalid batch", TreeOperation{Action: "upload", Additions: []TreeEntry{validMixed, foreignMixed, missingMixed}}, []FileRecord{*validMixedRecord})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("mixed valid/foreign/missing batch should fail as a whole, got %v", err)
	}
	if _, err := f.service.fileRow(f.ctx, validMixedRecord.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed mixed batch published its valid file row: %v", err)
	}
	headsAfterMixed, err := f.service.DriveHistory(f.ctx, f.owner, f.name, 1, 100)
	if err != nil || headsAfterMixed.Total != headsBeforeMixed.Total {
		t.Fatalf("failed mixed batch appended history: before=%d after=%+v err=%v", headsBeforeMixed.Total, headsAfterMixed, err)
	}
	if _, err := f.service.DriveSelection(f.ctx, f.owner, f.name, []string{alphaA.ID, foreignEntry.ID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mixed owned/foreign selection should fail entirely, got %v", err)
	}
	if _, err := f.service.DriveSelection(f.ctx, f.owner, f.name, []string{alphaA.ID, missingID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mixed owned/missing selection should fail entirely, got %v", err)
	}
}

func TestSQLDriveHistoryChangesPagesAndScopesOperation(t *testing.T) {
	f := newSQLDriveFixture(t)
	entry, _ := f.upload(f.owner, f.name, "nested/file.txt", "history payload")
	uploadHistory, err := f.service.DriveHistory(f.ctx, f.owner, f.name, 1, 1)
	if err != nil || len(uploadHistory.Items) != 1 {
		t.Fatalf("upload history: %+v err=%v", uploadHistory, err)
	}
	uploadFirst, err := f.service.DriveHistoryChanges(f.ctx, f.owner, uploadHistory.Items[0].ID, 1, 1)
	if err != nil || uploadFirst.Total < 2 || len(uploadFirst.Items) != 1 || uploadFirst.Items[0].Kind != "add" {
		t.Fatalf("SQL first stored upload change: %+v err=%v", uploadFirst, err)
	}
	uploadSecond, err := f.service.DriveHistoryChanges(f.ctx, f.owner, uploadHistory.Items[0].ID, 2, 1)
	if err != nil || uploadSecond.Total != uploadFirst.Total || len(uploadSecond.Items) != 1 || uploadSecond.Items[0].Kind != "add" || uploadSecond.Items[0].After == nil || uploadSecond.Items[0].After.Path != "nested/file.txt" {
		t.Fatalf("SQL second stored upload change: first=%+v second=%+v err=%v", uploadFirst, uploadSecond, err)
	}
	deleteID := uuid.New()
	deleteResult, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, currentDriveRevisionFor(f, f.owner, f.name), deleteID, "delete", "remove file", TreeOperation{Action: "delete", EntryIDs: []string{entry.ID}}, nil)
	if err != nil {
		t.Fatalf("delete operation: %+v %v", deleteResult, err)
	}
	first, err := f.service.DriveHistoryChanges(f.ctx, f.owner, deleteID, 1, 1)
	if err != nil || first.Total != 1 || len(first.Items) != 1 || first.Items[0].Kind != "delete" || first.Items[0].Before == nil || first.Items[0].Before.Path != "nested/file.txt" {
		t.Fatalf("SQL operation changes page should include deleted inner entry: %+v err=%v", first, err)
	}
	pastEnd, err := f.service.DriveHistoryChanges(f.ctx, f.owner, deleteID, 2, 1)
	if err != nil || pastEnd.Total != 1 || len(pastEnd.Items) != 0 {
		t.Fatalf("SQL empty changes page: %+v err=%v", pastEnd, err)
	}
	foreign := f.addOwner()
	_, err = f.service.DriveHistoryChanges(f.ctx, foreign, deleteID, 1, 50)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign SQL operation should look missing: %v", err)
	}
	var foreignDriveCount int
	if err := f.db.QueryRowContext(f.ctx, `SELECT count(*) FROM storage.drives WHERE owner_id=$1`, foreign).Scan(&foreignDriveCount); err != nil || foreignDriveCount != 0 {
		t.Fatalf("read for an owner without a drive must not provision one: count=%d err=%v", foreignDriveCount, err)
	}
}

func TestSQLDriveSharesPinnedSnapshotsAndOwnerControls(t *testing.T) {
	f := newSQLDriveFixture(t)
	report, _ := f.upload(f.owner, f.name, "docs/report.txt", "pinned content")
	plainShare, err := f.service.CreateDriveShare(f.ctx, f.owner, f.name, []string{report.ID}, "", nil)
	if err != nil || plainShare.PasswordRequired {
		t.Fatalf("create link share: share=%+v err=%v", plainShare, err)
	}
	plainCapability := driveShareCapability(t, plainShare)
	if public, err := f.service.DriveSharePublic(f.ctx, plainCapability); err != nil || public.PasswordRequired || public.FileCount != 1 {
		t.Fatalf("public link metadata: %+v %v", public, err)
	}

	secret := "Drive-" + uuid.NewString()
	passwordShare, err := f.service.CreateDriveShare(f.ctx, f.owner, f.name, []string{report.ID}, secret, nil)
	if err != nil || !passwordShare.PasswordRequired {
		t.Fatalf("create password share: share=%+v err=%v", passwordShare, err)
	}
	passwordCapability := driveShareCapability(t, passwordShare)
	if public, err := f.service.DriveSharePublic(f.ctx, passwordCapability); err != nil || !public.PasswordRequired {
		t.Fatalf("password share metadata: %+v %v", public, err)
	}
	if _, err := f.service.DriveShareDownload(f.ctx, passwordCapability, "incorrect password", "first-client"); !errors.Is(err, ErrSharePassword) {
		t.Fatalf("wrong password should fail: %v", err)
	}
	passwordFiles, err := f.service.DriveShareDownload(f.ctx, passwordCapability, secret, "first-client")
	if err != nil || len(passwordFiles) != 1 || passwordFiles[0].FileID != report.FileID {
		t.Fatalf("correct password download: files=%+v err=%v", passwordFiles, err)
	}

	expiresAt := time.Now().UTC().Add(900 * time.Millisecond)
	expiringShare, err := f.service.CreateDriveShare(f.ctx, f.owner, f.name, []string{report.ID}, "", &expiresAt)
	if err != nil {
		t.Fatalf("create expiring share: %v", err)
	}
	expiringCapability := driveShareCapability(t, expiringShare)
	if _, err := f.service.DriveSharePublic(f.ctx, expiringCapability); err != nil {
		t.Fatalf("fresh expiring share should be available: %v", err)
	}
	concurrentSecret := "Concurrent-" + uuid.NewString()
	concurrentShare, err := f.service.CreateDriveShare(f.ctx, f.owner, f.name, []string{report.ID}, concurrentSecret, nil)
	if err != nil {
		t.Fatalf("create rate-limit share: %v", err)
	}
	concurrentCapability := driveShareCapability(t, concurrentShare)

	otherOwner := f.addOwner()
	otherShares, err := f.service.ListDriveShares(f.ctx, otherOwner, "Other drive", "", "", 1, 10)
	if err != nil || otherShares.Total != 0 || len(otherShares.Items) != 0 {
		t.Fatalf("share owner boundary: page=%+v err=%v", otherShares, err)
	}
	if err := f.service.SetDriveShareRevoked(f.ctx, otherOwner, plainShare.ID, true, "wrong owner"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner should not revoke share: %v", err)
	}

	sharePages := map[uuid.UUID]bool{}
	for page := 1; ; page++ {
		listing, err := f.service.ListDriveShares(f.ctx, f.owner, f.name, "", "", page, 1)
		if err != nil {
			t.Fatalf("list share page %d: %v", page, err)
		}
		if listing.Total != 4 || listing.Page != page || listing.PageSize != 1 {
			t.Fatalf("share enumeration pagination: %+v", listing)
		}
		if len(listing.Items) == 0 {
			break
		}
		if sharePages[listing.Items[0].ID] {
			t.Fatalf("share repeated across pages: %+v", listing.Items[0])
		}
		sharePages[listing.Items[0].ID] = true
	}
	if len(sharePages) != 4 || !sharePages[plainShare.ID] || !sharePages[passwordShare.ID] || !sharePages[expiringShare.ID] || !sharePages[concurrentShare.ID] {
		t.Fatalf("share enumeration missed an item: %+v", sharePages)
	}

	// Removing the entry from the current drive tree must not alter a share's
	// immutable selected-file snapshot.
	head := currentDriveRevision(f)
	if _, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, head, uuid.New(), "delete", "remove source entry", TreeOperation{Action: "delete", EntryIDs: []string{report.ID}}, nil); err != nil {
		t.Fatalf("delete source entry: %v", err)
	}
	restarted := f.open()
	plainFiles, err := restarted.DriveShareDownload(f.ctx, plainCapability, "", "public-client")
	if err != nil || len(plainFiles) != 1 || plainFiles[0].FileID != report.FileID {
		t.Fatalf("pinned public share after source deletion/restart: files=%+v err=%v", plainFiles, err)
	}
	if raw, err := restarted.Get(f.ctx, plainFiles[0].FileID); err != nil || raw != "pinned content" {
		t.Fatalf("pinned object bytes after source deletion: %q %v", raw, err)
	}
	passwordFiles, err = restarted.DriveShareDownload(f.ctx, passwordCapability, secret, "first-client")
	if err != nil || len(passwordFiles) != 1 || passwordFiles[0].FileID != report.FileID {
		t.Fatalf("pinned password share after source deletion/restart: files=%+v err=%v", passwordFiles, err)
	}
	globalShares, err := restarted.ListDriveShares(f.ctx, f.owner, f.name, "", "", 1, 10)
	if err != nil || globalShares.Total != 4 {
		t.Fatalf("global owner list should retain pinned share after source deletion: %+v %v", globalShares, err)
	}

	if err := restarted.SetDriveShareRevoked(f.ctx, f.owner, plainShare.ID, true, "revoke fixture"); err != nil {
		t.Fatalf("revoke share: %v", err)
	}
	restartedAgain := f.open()
	if _, err := restartedAgain.DriveSharePublic(f.ctx, plainCapability); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revocation should persist across service restart: %v", err)
	}
	if err := restartedAgain.SetDriveShareRevoked(f.ctx, f.owner, plainShare.ID, false, "reenable fixture"); err != nil {
		t.Fatalf("re-enable share: %v", err)
	}
	if _, err := f.open().DriveSharePublic(f.ctx, plainCapability); err != nil {
		t.Fatalf("re-enable should persist across service restart: %v", err)
	}

	const attempts = 12
	start := make(chan struct{})
	results := make(chan error, attempts)
	var workers sync.WaitGroup
	workers.Add(attempts)
	concurrentService := f.open()
	for i := 0; i < attempts; i++ {
		go func() {
			defer workers.Done()
			<-start
			_, err := concurrentService.DriveShareDownload(f.ctx, concurrentCapability, "wrong concurrent password", "same-client-key")
			results <- err
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	passwordFailures, rateLimited := 0, 0
	for err := range results {
		switch {
		case errors.Is(err, ErrSharePassword):
			passwordFailures++
		case errors.Is(err, ErrShareRateLimited):
			rateLimited++
		default:
			t.Fatalf("unexpected concurrent password result: %v", err)
		}
	}
	if passwordFailures != 10 || rateLimited != 2 {
		t.Fatalf("concurrent password throttle: wrong-password=%d rate-limited=%d, want 10 and 2", passwordFailures, rateLimited)
	}
	var clientCount, globalCount int
	if err := f.db.QueryRowContext(f.ctx, `SELECT max(failed_attempts) FILTER(WHERE client_key='same-client-key'),max(failed_attempts) FILTER(WHERE client_key='global') FROM storage.drive_share_rate_limits WHERE share_id=$1`, concurrentShare.ID).Scan(&clientCount, &globalCount); err != nil {
		t.Fatalf("read persisted password counters: %v", err)
	}
	if clientCount != 10 || globalCount != 10 {
		t.Fatalf("SQL rate counters should equal the ten accepted failures: client=%d global=%d", clientCount, globalCount)
	}

	var auditLeaks int
	if err := f.db.QueryRowContext(f.ctx, `SELECT count(*) FROM audit.events WHERE actor_id=$1 AND (coalesce(summary,'')||coalesce(reason,'')||coalesce(detail::text,'')) LIKE '%'||$2||'%'`, f.owner, secret).Scan(&auditLeaks); err != nil {
		t.Fatalf("check audit for plaintext share password: %v", err)
	}
	if auditLeaks != 0 {
		t.Fatalf("share password appeared in %d audit event(s)", auditLeaks)
	}
	var storedHash string
	if err := f.db.QueryRowContext(f.ctx, `SELECT password_hash FROM storage.drive_share_revisions WHERE share_id=$1 AND revision_no=1`, passwordShare.ID).Scan(&storedHash); err != nil {
		t.Fatalf("read stored share credential hash: %v", err)
	}
	if storedHash == secret || !strings.HasPrefix(storedHash, "$2") {
		t.Fatalf("share credential was not stored as a one-way password hash")
	}

	if wait := time.Until(expiresAt) + 25*time.Millisecond; wait > 0 {
		time.Sleep(wait)
	}
	if _, err := f.open().DriveSharePublic(f.ctx, expiringCapability); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired share metadata should be unavailable: %v", err)
	}
	if _, err := f.open().DriveShareDownload(f.ctx, expiringCapability, "", "expired-client"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired share download should be unavailable: %v", err)
	}
}

func TestSQLDriveBeforeRestoreMergesWithoutResettingHead(t *testing.T) {
	f := newSQLDriveFixture(t)
	target, _ := f.upload(f.owner, f.name, "target.txt", "historical target")
	f.upload(f.owner, f.name, "unrelated.txt", "keep this")
	operationID := uuid.New()
	current := currentDriveRevision(f)
	if _, err := f.service.ApplyDriveOperation(f.ctx, f.owner, f.name, current, operationID, "rename", "rename target", TreeOperation{Action: "rename", EntryIDs: []string{target.ID}, Name: "renamed.txt"}, nil); err != nil {
		t.Fatalf("rename target: %v", err)
	}
	f.upload(f.owner, f.name, "later.txt", "added after rename")
	head := currentDriveRevision(f)
	restored, err := f.service.RestoreDriveEntries(f.ctx, f.owner, f.name, head, uuid.New(), operationID, "before", []string{target.ID}, "", false, "restore target before rename")
	if err != nil || restored.Revision != head+1 {
		t.Fatalf("selected before restore: result=%+v err=%v", restored, err)
	}
	root, err := f.service.ListDriveEntries(f.ctx, f.owner, f.name, "", "", 1, 20)
	if err != nil || root.Revision != head+1 || root.Total != 3 {
		t.Fatalf("restore should append a head and preserve unrelated files: page=%+v err=%v", root, err)
	}
	if got := driveEntryByPath(t, root, "target.txt"); got.ID != target.ID || got.FileID != target.FileID {
		t.Fatalf("restore should retain selected historical identity: %+v", got)
	}
	for _, name := range []string{"unrelated.txt", "later.txt"} {
		if _, ok := func() (TreeEntry, bool) {
			for _, entry := range root.Items {
				if entry.Path == name {
					return entry, true
				}
			}
			return TreeEntry{}, false
		}(); !ok {
			t.Fatalf("restore removed unrelated current entry %q", name)
		}
	}
	if raw, err := f.service.Get(f.ctx, target.FileID); err != nil || raw != "historical target" {
		t.Fatalf("restoring metadata changed immutable content: %q %v", raw, err)
	}
}

func driveShareCapability(t *testing.T, share DriveShare) uuid.UUID {
	t.Helper()
	const prefix = "/file-shares/"
	if !strings.HasPrefix(share.URL, prefix) {
		t.Fatalf("unexpected share URL shape %q", share.URL)
	}
	capability, err := uuid.Parse(strings.TrimPrefix(share.URL, prefix))
	if err != nil {
		t.Fatalf("parse share capability: %v", err)
	}
	return capability
}
