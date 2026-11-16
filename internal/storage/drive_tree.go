package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const MaxDriveUploadFiles = 500

type DriveEntriesPage struct {
	Items     []TreeEntry `json:"items"`
	Directory string      `json:"directory"`
	Revision  int64       `json:"revision"`
	Total     int         `json:"total"`
	Page      int         `json:"page"`
	PageSize  int         `json:"pageSize"`
}

type DriveHistoryItem struct {
	ID           uuid.UUID  `json:"id"`
	Revision     int64      `json:"revision"`
	Action       string     `json:"action"`
	ActorID      uuid.UUID  `json:"actorId"`
	ActorName    string     `json:"actorName,omitempty"`
	Reason       string     `json:"reason"`
	CreatedAt    time.Time  `json:"createdAt"`
	ChangeCount  int        `json:"changeCount"`
	FileCount    int        `json:"fileCount"`
	RestoredFrom *uuid.UUID `json:"restoredFrom,omitempty"`
	changes      []TreeChange
	driveID      uuid.UUID
	requestHash  string
}

type DriveHistoryPage struct {
	Items    []DriveHistoryItem `json:"items"`
	Total    int                `json:"total"`
	Page     int                `json:"page"`
	PageSize int                `json:"pageSize"`
}

type DriveHistoryDetail struct {
	Items     []TreeEntry  `json:"items"`
	Changes   []TreeChange `json:"changes"`
	Directory string       `json:"directory"`
	Revision  int64        `json:"revision"`
	Total     int          `json:"total"`
	Page      int          `json:"page"`
	PageSize  int          `json:"pageSize"`
}

type DriveHistoryChangesPage struct {
	Items    []TreeChange `json:"items"`
	Total    int          `json:"total"`
	Page     int          `json:"page"`
	PageSize int          `json:"pageSize"`
}

type DriveMutationResult struct {
	Revision int64       `json:"revision"`
	Items    []TreeEntry `json:"items,omitempty"`
}

// ListDriveEntries performs owner filtering, directory filtering, search,
// count, and pagination in SQL. The in-memory path exists only for isolated
// unit fixtures without a configured PostgreSQL database.
func (s *Service) ListDriveEntries(ctx context.Context, owner uuid.UUID, displayName, directory, query string, page, pageSize int) (DriveEntriesPage, error) {
	out := DriveEntriesPage{Items: []TreeEntry{}, Directory: directory, Page: page, PageSize: pageSize}
	if owner == uuid.Nil || !validTreeDirectory(directory) || page < 1 || pageSize < 1 || pageSize > 100 || len(query) > 512 {
		return out, ErrInvalid
	}
	drive, err := s.EnsureUserDrive(ctx, owner, displayName)
	if err != nil {
		return out, err
	}
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		all := cloneTree(s.driveSnapshots[drive.ID][drive.RevisionNo])
		children, err := ListTreeEntries(all, directory, query)
		if err != nil {
			return out, err
		}
		out.Revision = drive.RevisionNo
		out.Total = len(children)
		start := min((page-1)*pageSize, len(children))
		out.Items = append(out.Items, children[start:min(start+pageSize, len(children))]...)
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `SELECT revision_no FROM storage.drives WHERE id=$1 AND owner_id=$2`, drive.ID, owner).Scan(&out.Revision); err != nil {
		return out, err
	}
	if out.Revision == 0 {
		if directory != "" {
			return out, ErrNotFound
		}
		return out, tx.Commit()
	}
	var operationID uuid.UUID
	if err := tx.QueryRowContext(ctx, `SELECT id FROM storage.drive_operations WHERE drive_id=$1 AND revision_no=$2`, drive.ID, out.Revision).Scan(&operationID); err != nil {
		return out, err
	}
	parentExpr := `CASE WHEN position('/' in path)=0 THEN '' ELSE regexp_replace(path,'/[^/]+$','') END`
	filter := parentExpr + `=$2 AND ($3='' OR position(lower($3) in lower(name))>0)`
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM storage.drive_operation_entries WHERE operation_id=$1 AND `+filter, operationID, directory, query).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT entry_id,path,name,kind,COALESCE(file_id::text,''),size_bytes,created_at,content_type,checksum,implicit
	 FROM storage.drive_operation_entries WHERE operation_id=$1 AND `+filter+
		` ORDER BY CASE kind WHEN 'directory' THEN 0 ELSE 1 END,lower(name),name,entry_id LIMIT $4 OFFSET $5`, operationID, directory, query, pageSize, (page-1)*pageSize)
	if err != nil {
		return out, err
	}
	out.Items, err = scanTreeEntries(rows)
	if err != nil {
		return out, err
	}
	if directory != "" {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage.drive_operation_entries WHERE operation_id=$1 AND path=$2 AND kind='directory')`, operationID, directory).Scan(&exists); err != nil {
			return out, err
		}
		if !exists {
			return out, ErrNotFound
		}
	}
	return out, tx.Commit()
}

func scanTreeEntries(rows *sql.Rows) ([]TreeEntry, error) {
	defer rows.Close()
	out := []TreeEntry{}
	for rows.Next() {
		var entry TreeEntry
		if err := rows.Scan(&entry.ID, &entry.Path, &entry.Name, &entry.Kind, &entry.FileID, &entry.Size, &entry.CreatedAt, &entry.ContentType, &entry.Checksum, &entry.Implicit); err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

func (s *Service) driveSnapshot(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, driveID uuid.UUID, revision int64) ([]TreeEntry, error) {
	if revision == 0 {
		return []TreeEntry{}, nil
	}
	var operationID uuid.UUID
	if err := q.QueryRowContext(ctx, `SELECT id FROM storage.drive_operations WHERE drive_id=$1 AND revision_no=$2`, driveID, revision).Scan(&operationID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT entry_id,path,name,kind,COALESCE(file_id::text,''),size_bytes,created_at,content_type,checksum,implicit FROM storage.drive_operation_entries WHERE operation_id=$1 ORDER BY path`, operationID)
	if err != nil {
		return nil, err
	}
	return scanTreeEntries(rows)
}

// DriveSelection resolves owner-selected entry identities against one current
// snapshot and returns each selected root with its complete subtree. Nested
// selections are normalized so a folder and one of its descendants do not
// duplicate downloads or extraction input.
func (s *Service) DriveSelection(ctx context.Context, owner uuid.UUID, displayName string, entryIDs []string) ([]TreeEntry, error) {
	if owner == uuid.Nil || len(entryIDs) == 0 || len(entryIDs) > MaxDriveUploadFiles {
		return nil, ErrInvalid
	}
	drive, err := s.EnsureUserDrive(ctx, owner, displayName)
	if err != nil {
		return nil, err
	}
	var snapshot []TreeEntry
	if s.db == nil {
		s.mu.RLock()
		snapshot = cloneTree(s.driveSnapshots[drive.ID][s.drives[drive.ID].RevisionNo])
		s.mu.RUnlock()
	} else {
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT revision_no FROM storage.drives WHERE id=$1 AND owner_id=$2`, drive.ID, owner).Scan(&revision); err != nil {
			return nil, err
		}
		snapshot, err = s.driveSnapshot(ctx, tx, uuid.MustParse(drive.ID), revision)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	roots, err := selectedTreeRoots(snapshot, entryIDs)
	if err != nil {
		return nil, err
	}
	out := make([]TreeEntry, 0)
	for _, root := range roots {
		out = append(out, subtreeFor(snapshot, root)...)
	}
	sortTree(out)
	return out, nil
}

type drivePlan func(current []TreeEntry) (TreePlan, error)

// ApplyDriveOperation commits staged userdata rows, one operation record, its
// full resulting snapshot, and the current-head pointer in one SQL transaction.
// Immutable bytes are uploaded before this call; failed SQL work publishes no
// file registry rows or partial tree.
func (s *Service) ApplyDriveOperation(ctx context.Context, owner uuid.UUID, displayName string, expectedRevision int64, operationID uuid.UUID, action, reason string, op TreeOperation, staged []FileRecord) (DriveMutationResult, error) {
	if operationID == uuid.Nil {
		operationID = uuid.New()
	}
	if action == "" {
		action = op.Action
	}
	if !validDriveAction(action) || owner == uuid.Nil || expectedRevision < 0 || len(reason) > 2048 || len(staged) > MaxDriveUploadFiles {
		return DriveMutationResult{}, ErrInvalid
	}
	for _, record := range staged {
		if record.OwnerID != owner || record.Category != UserData || record.ObjectKey != record.ID || record.ID == "" {
			return DriveMutationResult{}, ErrInvalid
		}
	}
	drive, err := s.EnsureUserDrive(ctx, owner, displayName)
	if err != nil {
		return DriveMutationResult{}, err
	}
	build := func(current []TreeEntry) (TreePlan, error) {
		plan, err := PlanTreeOperation(current, op, func() string { return uuid.NewString() }, time.Now().UTC())
		if err == nil {
			materializeDriveDirectoryIDs(&plan, current)
		}
		return plan, err
	}
	requestHash := driveOperationFingerprint(expectedRevision, action, reason, op, staged)
	allowRebase := action == "upload" && op.Action == "upload" && len(staged) > 0 && len(op.Additions) > 0
	return s.commitDriveSnapshot(ctx, owner, drive, expectedRevision, operationID, action, reason, requestHash, nil, staged, allowRebase, build)
}

func driveOperationFingerprint(expectedRevision int64, action, reason string, op TreeOperation, staged []FileRecord) string {
	ids := append([]string(nil), op.EntryIDs...)
	sort.Strings(ids)
	type objectFingerprint struct {
		Name, Path, Kind, ContentType, Checksum string
		Size                                    int64
	}
	objects := make([]objectFingerprint, 0, len(staged)+len(op.Additions))
	for _, record := range staged {
		objects = append(objects, objectFingerprint{record.Name, record.Path, "file", record.ContentType, record.Checksum, record.Size})
	}
	for _, entry := range op.Additions {
		objects = append(objects, objectFingerprint{entry.Name, entry.Path, string(entry.Kind), entry.ContentType, entry.Checksum, entry.Size})
	}
	sort.Slice(objects, func(i, j int) bool {
		if objects[i].Path != objects[j].Path {
			return objects[i].Path < objects[j].Path
		}
		if objects[i].Name != objects[j].Name {
			return objects[i].Name < objects[j].Name
		}
		return objects[i].Checksum < objects[j].Checksum
	})
	value := struct {
		ExpectedRevision                      int64
		Action, Reason, DestinationPath, Name string
		Replace                               bool
		EntryIDs                              []string
		Objects                               []objectFingerprint
	}{expectedRevision, action, reason, op.DestinationPath, op.Name, op.Replace, ids, objects}
	encoded, _ := json.Marshal(value)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// Problem manifests use `dir:<path>` as a virtual folder identity. Personal
// drives persist folders, so materialize those helper IDs as UUIDs before
// writing an operation snapshot while retaining their implicit flag.
func materializeDriveDirectoryIDs(plan *TreePlan, current []TreeEntry) {
	if plan == nil {
		return
	}
	for i := range plan.Entries {
		entry := &plan.Entries[i]
		if entry.Kind == TreeDirectory {
			if strings.HasPrefix(entry.ID, "dir:") {
				entry.ID = uuid.NewString()
			}
			// A folder that enters the personal drive is persistent, whether it
			// came from an explicit mkdir or an inferred parent path.
			entry.Implicit = false
		}
	}
	*plan = makeTreePlan(current, plan.Entries)
}

func validDriveAction(action string) bool {
	switch action {
	case "upload", "mkdir", "rename", "move", "copy", "delete", "extract", "restore":
		return true
	default:
		return false
	}
}

func (s *Service) commitDriveSnapshot(ctx context.Context, owner uuid.UUID, drive Drive, expectedRevision int64, operationID uuid.UUID, action, reason, requestHash string, restoredFrom *uuid.UUID, staged []FileRecord, allowRebase bool, build drivePlan) (DriveMutationResult, error) {
	if s.db == nil {
		return s.commitDriveSnapshotMemory(owner, drive, expectedRevision, operationID, action, reason, requestHash, restoredFrom, staged, allowRebase, build)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return DriveMutationResult{}, err
	}
	defer tx.Rollback()
	var head int64
	if err := tx.QueryRowContext(ctx, `SELECT revision_no FROM storage.drives WHERE id=$1 AND owner_id=$2 FOR UPDATE`, drive.ID, owner).Scan(&head); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DriveMutationResult{}, ErrNotFound
		}
		return DriveMutationResult{}, err
	}
	if prior, err := driveOperationByID(ctx, tx, operationID); err == nil {
		if prior.driveID != uuid.MustParse(drive.ID) || prior.ActorID != owner || prior.Action != action || prior.requestHash != requestHash {
			return DriveMutationResult{}, ErrDriveOperationConflict
		}
		return DriveMutationResult{Revision: prior.Revision, Items: changedAfterEntries(prior.changes)}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return DriveMutationResult{}, err
	}
	if action == "upload" {
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage.drive_pending_uploads WHERE owner_id=$1 AND operation_id=$2)`, owner, operationID).Scan(&pending); err != nil {
			return DriveMutationResult{}, err
		}
		if pending {
			return DriveMutationResult{}, ErrDrivePendingUpload
		}
	}
	if expectedRevision > head || head != expectedRevision && !allowRebase {
		return DriveMutationResult{}, ErrDriveRevisionConflict
	}
	current, err := s.driveSnapshot(ctx, tx, uuid.MustParse(drive.ID), head)
	if err != nil {
		return DriveMutationResult{}, err
	}
	plan, err := build(current)
	if err != nil {
		return DriveMutationResult{}, err
	}
	if len(plan.Changes) == 0 {
		return DriveMutationResult{Revision: head}, tx.Commit()
	}
	for _, record := range staged {
		if err := insertFile(ctx, tx, record); err != nil {
			return DriveMutationResult{}, err
		}
	}
	if err := validateDriveFileRefs(ctx, tx, owner, plan.Entries); err != nil {
		return DriveMutationResult{}, err
	}
	next := head + 1
	changeBytes, err := json.Marshal(plan.Changes)
	if err != nil {
		return DriveMutationResult{}, err
	}
	fileCount := countTreeFiles(plan.Entries)
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_operations(id,drive_id,revision_no,action,actor_id,reason,restored_from,request_hash,change_count,file_count,changes,created_at)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, operationID, drive.ID, next, action, owner, reason, restoredFrom, requestHash, len(plan.Changes), fileCount, changeBytes, now); err != nil {
		return DriveMutationResult{}, err
	}
	if err := insertDriveSnapshot(ctx, tx, operationID, plan.Entries); err != nil {
		return DriveMutationResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE storage.drives SET revision_no=$2 WHERE id=$1`, drive.ID, next); err != nil {
		return DriveMutationResult{}, err
	}
	detail, _ := json.Marshal(map[string]any{"operationId": operationID, "revision": next, "changeCount": len(plan.Changes), "fileCount": fileCount})
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail)
	 VALUES($1,'user','drive_'||$2,$3,'storage.drives',$4,'update personal file drive',$5,$6)`, uuid.New(), action, owner, drive.ID, reason, detail); err != nil {
		return DriveMutationResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return DriveMutationResult{}, err
	}
	items := changedAfterEntries(plan.Changes)
	return DriveMutationResult{Revision: next, Items: items}, nil
}

func driveOperationByID(ctx context.Context, tx *sql.Tx, id uuid.UUID) (DriveHistoryItem, error) {
	var item DriveHistoryItem
	var driveID uuid.UUID
	var restored sql.NullString
	var changeBytes []byte
	err := tx.QueryRowContext(ctx, `SELECT o.drive_id,o.revision_no,o.action,o.actor_id,COALESCE(u.display_name,''),o.reason,o.created_at,o.change_count,o.file_count,o.restored_from,o.request_hash,o.changes
	 FROM storage.drive_operations o JOIN auth.users u ON u.id=o.actor_id WHERE o.id=$1`, id).Scan(
		&driveID, &item.Revision, &item.Action, &item.ActorID, &item.ActorName, &item.Reason, &item.CreatedAt, &item.ChangeCount, &item.FileCount, &restored, &item.requestHash, &changeBytes)
	if err != nil {
		return item, err
	}
	item.ID = id
	if err := json.Unmarshal(changeBytes, &item.changes); err != nil {
		return item, err
	}
	if restored.Valid {
		u := uuid.MustParse(restored.String)
		item.RestoredFrom = &u
	}
	// Caller validates the drive after loading the row.
	item.driveID = driveID
	return item, nil
}

func validateDriveFileRefs(ctx context.Context, tx *sql.Tx, owner uuid.UUID, entries []TreeEntry) error {
	ids := make([]string, 0)
	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.Kind != TreeFile {
			continue
		}
		id, err := uuid.Parse(entry.FileID)
		if err != nil || id == uuid.Nil {
			return ErrInvalid
		}
		if !seen[id.String()] {
			seen[id.String()] = true
			ids = append(ids, id.String())
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM storage.files WHERE id=ANY($1::uuid[]) AND category='userdata' AND owner_id=$2 AND object_key=id::text`, ids, owner).Scan(&count); err != nil {
		return err
	}
	if count != len(ids) {
		return ErrNotFound
	}
	return nil
}

func insertDriveSnapshot(ctx context.Context, tx *sql.Tx, operationID uuid.UUID, entries []TreeEntry) error {
	type snapshotEntry struct {
		EntryID     string     `json:"entry_id"`
		Path        string     `json:"path"`
		Name        string     `json:"name"`
		Kind        string     `json:"kind"`
		FileID      *uuid.UUID `json:"file_id"`
		Size        int64      `json:"size_bytes"`
		CreatedAt   time.Time  `json:"created_at"`
		ContentType string     `json:"content_type"`
		Checksum    string     `json:"checksum"`
		Implicit    bool       `json:"implicit"`
	}
	validated := make([]snapshotEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.ID == "" || !validTreePath(entry.Path) || !validTreeName(entry.Name) || pathBase(entry.Path) != entry.Name {
			return ErrInvalid
		}
		var fileID *uuid.UUID
		if entry.Kind == TreeFile {
			parsed, err := uuid.Parse(entry.FileID)
			if err != nil || entry.Size < 0 {
				return ErrInvalid
			}
			fileID = &parsed
		} else if entry.Kind != TreeDirectory {
			return ErrInvalid
		}
		validated = append(validated, snapshotEntry{entry.ID, entry.Path, entry.Name, string(entry.Kind), fileID, entry.Size, entry.CreatedAt, entry.ContentType, entry.Checksum, entry.Implicit})
	}
	for start := 0; start < len(validated); start += 500 {
		end := min(start+500, len(validated))
		payload, err := json.Marshal(validated[start:end])
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_operation_entries(operation_id,entry_id,path,name,kind,file_id,size_bytes,created_at,content_type,checksum,implicit)
		 SELECT $1,x.entry_id,x.path,x.name,x.kind,x.file_id,x.size_bytes,x.created_at,x.content_type,x.checksum,x.implicit
		 FROM jsonb_to_recordset($2::jsonb) AS x(entry_id text,path text,name text,kind text,file_id uuid,size_bytes bigint,created_at timestamptz,content_type text,checksum text,implicit boolean)`, operationID, payload); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) commitDriveSnapshotMemory(owner uuid.UUID, drive Drive, expected int64, operationID uuid.UUID, action, reason, requestHash string, restoredFrom *uuid.UUID, staged []FileRecord, allowRebase bool, build drivePlan) (DriveMutationResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	currentDrive := s.drives[drive.ID]
	if currentDrive == nil || currentDrive.OwnerID != owner.String() {
		return DriveMutationResult{}, ErrNotFound
	}
	for _, item := range s.driveHistory[drive.ID] {
		if item.ID == operationID {
			if item.ActorID != owner || item.Action != action || item.requestHash != requestHash {
				return DriveMutationResult{}, ErrDriveOperationConflict
			}
			return DriveMutationResult{Revision: item.Revision, Items: changedAfterEntries(item.changes)}, nil
		}
	}
	if action == "upload" {
		if _, exists := s.drivePendingUploads[owner.String()+":"+operationID.String()]; exists {
			return DriveMutationResult{}, ErrDrivePendingUpload
		}
	}
	if expected > currentDrive.RevisionNo || currentDrive.RevisionNo != expected && !allowRebase {
		return DriveMutationResult{}, ErrDriveRevisionConflict
	}
	base := expected
	if allowRebase {
		base = currentDrive.RevisionNo
	}
	plan, err := build(cloneTree(s.driveSnapshots[drive.ID][base]))
	if err != nil {
		return DriveMutationResult{}, err
	}
	if len(plan.Changes) == 0 {
		return DriveMutationResult{Revision: base}, nil
	}
	stagedByID := make(map[string]*FileRecord, len(staged))
	for i := range staged {
		record := staged[i]
		if record.ID == "" || stagedByID[record.ID] != nil {
			return DriveMutationResult{}, ErrInvalid
		}
		stagedByID[record.ID] = &record
	}
	for _, entry := range plan.Entries {
		if entry.Kind != TreeFile {
			continue
		}
		record := stagedByID[entry.FileID]
		if record == nil {
			record = s.files[entry.FileID]
		}
		if record == nil || record.OwnerID != owner || record.Category != UserData {
			return DriveMutationResult{}, ErrNotFound
		}
	}
	for id, record := range stagedByID {
		s.files[id] = record
	}
	next := base + 1
	currentDrive.RevisionNo = next
	changes := append([]TreeChange{}, plan.Changes...)
	s.driveSnapshots[drive.ID][next] = cloneTree(plan.Entries)
	s.driveHistory[drive.ID] = append(s.driveHistory[drive.ID], DriveHistoryItem{
		ID: operationID, Revision: next, Action: action, ActorID: owner, Reason: reason,
		CreatedAt: time.Now().UTC(), ChangeCount: len(changes), FileCount: countTreeFiles(plan.Entries),
		RestoredFrom: restoredFrom, changes: changes, driveID: uuid.MustParse(drive.ID), requestHash: requestHash,
	})
	return DriveMutationResult{Revision: next, Items: changedAfterEntries(changes)}, nil
}

func changedAfterEntries(changes []TreeChange) []TreeEntry {
	out := make([]TreeEntry, 0)
	for _, change := range changes {
		if change.After != nil {
			out = append(out, *change.After)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func countTreeFiles(entries []TreeEntry) int {
	count := 0
	for _, entry := range entries {
		if entry.Kind == TreeFile {
			count++
		}
	}
	return count
}

// RestoreDriveEntries appends a selected restore operation from the selected
// before/after snapshot of a prior operation; it never changes that history.
func (s *Service) RestoreDriveEntries(ctx context.Context, owner uuid.UUID, displayName string, expectedRevision int64, operationID, sourceOperationID uuid.UUID, source string, entryIDs []string, destinationPath string, replace bool, reason string) (DriveMutationResult, error) {
	if owner == uuid.Nil || expectedRevision < 0 || source != "before" && source != "after" || sourceOperationID == uuid.Nil || len(entryIDs) == 0 || len(reason) > 2048 {
		return DriveMutationResult{}, ErrInvalid
	}
	if operationID == uuid.Nil {
		operationID = uuid.New()
	}
	restoreOp := TreeOperation{Action: "restore", EntryIDs: entryIDs, DestinationPath: destinationPath, Replace: replace}
	requestHash := driveOperationFingerprint(expectedRevision, "restore:"+source+":"+sourceOperationID.String(), reason, restoreOp, nil)
	drive, err := s.EnsureUserDrive(ctx, owner, displayName)
	if err != nil {
		return DriveMutationResult{}, err
	}
	var fromRevision int64
	var sourceSnapshot []TreeEntry
	var sourcePointer = sourceOperationID
	if s.db == nil {
		found := func() bool {
			s.mu.RLock()
			defer s.mu.RUnlock()
			for _, item := range s.driveHistory[drive.ID] {
				if item.ID != sourceOperationID {
					continue
				}
				fromRevision = item.Revision
				if source == "before" {
					fromRevision--
				}
				if fromRevision >= 0 {
					sourceSnapshot = cloneTree(s.driveSnapshots[drive.ID][fromRevision])
				}
				return true
			}
			return false
		}()
		if !found {
			return DriveMutationResult{}, ErrNotFound
		}
		build := func(current []TreeEntry) (TreePlan, error) {
			plan, err := PlanTreeRestore(current, sourceSnapshot, entryIDs, destinationPath, replace, func() string { return uuid.NewString() }, time.Now().UTC())
			if err == nil {
				materializeDriveDirectoryIDs(&plan, current)
			}
			return plan, err
		}
		return s.commitDriveSnapshotMemory(owner, drive, expectedRevision, operationID, "restore", reason, requestHash, &sourcePointer, nil, false, build)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return DriveMutationResult{}, err
	}
	defer tx.Rollback()
	var head int64
	if err := tx.QueryRowContext(ctx, `SELECT revision_no FROM storage.drives WHERE id=$1 AND owner_id=$2 FOR UPDATE`, drive.ID, owner).Scan(&head); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DriveMutationResult{}, ErrNotFound
		}
		return DriveMutationResult{}, err
	}
	if prior, err := driveOperationByID(ctx, tx, operationID); err == nil {
		if prior.driveID != uuid.MustParse(drive.ID) || prior.ActorID != owner || prior.Action != "restore" || prior.requestHash != requestHash {
			return DriveMutationResult{}, ErrDriveOperationConflict
		}
		return DriveMutationResult{Revision: prior.Revision}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return DriveMutationResult{}, err
	}
	if head != expectedRevision {
		return DriveMutationResult{}, ErrDriveRevisionConflict
	}
	var sourceDrive uuid.UUID
	if err := tx.QueryRowContext(ctx, `SELECT drive_id,revision_no FROM storage.drive_operations WHERE id=$1`, sourceOperationID).Scan(&sourceDrive, &fromRevision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DriveMutationResult{}, ErrNotFound
		}
		return DriveMutationResult{}, err
	}
	if sourceDrive != uuid.MustParse(drive.ID) {
		return DriveMutationResult{}, ErrNotFound
	}
	if source == "before" {
		fromRevision--
	}
	if fromRevision < 0 {
		sourceSnapshot = []TreeEntry{}
	} else {
		sourceSnapshot, err = s.driveSnapshot(ctx, tx, sourceDrive, fromRevision)
		if err != nil {
			return DriveMutationResult{}, err
		}
	}
	current, err := s.driveSnapshot(ctx, tx, uuid.MustParse(drive.ID), head)
	if err != nil {
		return DriveMutationResult{}, err
	}
	plan, err := PlanTreeRestore(current, sourceSnapshot, entryIDs, destinationPath, replace, func() string { return uuid.NewString() }, time.Now().UTC())
	if err != nil {
		return DriveMutationResult{}, err
	}
	materializeDriveDirectoryIDs(&plan, current)
	if len(plan.Changes) == 0 {
		return DriveMutationResult{Revision: head}, tx.Commit()
	}
	return s.commitDrivePlanInTx(ctx, tx, owner, drive, head, operationID, "restore", reason, requestHash, &sourcePointer, plan)
}

func (s *Service) commitDrivePlanInTx(ctx context.Context, tx *sql.Tx, owner uuid.UUID, drive Drive, head int64, operationID uuid.UUID, action, reason, requestHash string, restoredFrom *uuid.UUID, plan TreePlan) (DriveMutationResult, error) {
	if err := validateDriveFileRefs(ctx, tx, owner, plan.Entries); err != nil {
		return DriveMutationResult{}, err
	}
	next, now := head+1, time.Now().UTC()
	changeBytes, err := json.Marshal(plan.Changes)
	if err != nil {
		return DriveMutationResult{}, err
	}
	fileCount := countTreeFiles(plan.Entries)
	if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_operations(id,drive_id,revision_no,action,actor_id,reason,restored_from,request_hash,change_count,file_count,changes,created_at)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, operationID, drive.ID, next, action, owner, reason, restoredFrom, requestHash, len(plan.Changes), fileCount, changeBytes, now); err != nil {
		return DriveMutationResult{}, err
	}
	if err := insertDriveSnapshot(ctx, tx, operationID, plan.Entries); err != nil {
		return DriveMutationResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE storage.drives SET revision_no=$2 WHERE id=$1`, drive.ID, next); err != nil {
		return DriveMutationResult{}, err
	}
	detail, _ := json.Marshal(map[string]any{"operationId": operationID, "revision": next, "changeCount": len(plan.Changes), "fileCount": fileCount, "restoredFrom": restoredFrom})
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail)
	 VALUES($1,'user','drive_restore',$2,'storage.drives',$3,'restore personal drive selection',$4,$5)`, uuid.New(), owner, drive.ID, reason, detail); err != nil {
		return DriveMutationResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return DriveMutationResult{}, err
	}
	return DriveMutationResult{Revision: next}, nil
}

func (s *Service) DriveHistory(ctx context.Context, owner uuid.UUID, displayName string, page, pageSize int) (DriveHistoryPage, error) {
	out := DriveHistoryPage{Items: []DriveHistoryItem{}, Page: page, PageSize: pageSize}
	if owner == uuid.Nil || page < 1 || pageSize < 1 || pageSize > 100 {
		return out, ErrInvalid
	}
	drive, err := s.EnsureUserDrive(ctx, owner, displayName)
	if err != nil {
		return out, err
	}
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		all := append([]DriveHistoryItem{}, s.driveHistory[drive.ID]...)
		for i := range all {
			all[i].changes = nil
		}
		sort.Slice(all, func(i, j int) bool { return all[i].Revision > all[j].Revision })
		out.Total = len(all)
		start := min((page-1)*pageSize, len(all))
		out.Items = append(out.Items, all[start:min(start+pageSize, len(all))]...)
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM storage.drive_operations WHERE drive_id=$1`, drive.ID).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT o.id,o.revision_no,o.action,o.actor_id,COALESCE(u.display_name,''),o.reason,o.created_at,o.change_count,o.file_count,o.restored_from
	 FROM storage.drive_operations o JOIN auth.users u ON u.id=o.actor_id WHERE o.drive_id=$1 ORDER BY o.revision_no DESC LIMIT $2 OFFSET $3`, drive.ID, pageSize, (page-1)*pageSize)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var item DriveHistoryItem
		var restored sql.NullString
		if err := rows.Scan(&item.ID, &item.Revision, &item.Action, &item.ActorID, &item.ActorName, &item.Reason, &item.CreatedAt, &item.ChangeCount, &item.FileCount, &restored); err != nil {
			rows.Close()
			return out, err
		}
		if restored.Valid {
			u := uuid.MustParse(restored.String)
			item.RestoredFrom = &u
		}
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	return out, tx.Commit()
}

// DriveHistoryChanges returns the complete ordered change list for one owned operation.
func (s *Service) DriveHistoryChanges(ctx context.Context, owner uuid.UUID, operationID uuid.UUID, page, pageSize int) (DriveHistoryChangesPage, error) {
	out := DriveHistoryChangesPage{Items: []TreeChange{}, Page: page, PageSize: pageSize}
	if owner == uuid.Nil || operationID == uuid.Nil || page < 1 || pageSize < 1 || pageSize > 100 {
		return out, ErrInvalid
	}
	maxInt := int(^uint(0) >> 1)
	if page > maxInt/pageSize {
		return out, ErrInvalid
	}
	offset := (page - 1) * pageSize
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		driveID, exists := s.ownerDrives[owner.String()]
		if !exists {
			return out, ErrNotFound
		}
		for _, operation := range s.driveHistory[driveID] {
			if operation.ID != operationID {
				continue
			}
			out.Total = len(operation.changes)
			start := min(offset, out.Total)
			out.Items = append(out.Items, operation.changes[start:min(start+pageSize, out.Total)]...)
			return out, nil
		}
		return out, ErrNotFound
	}
	var changeBytes []byte
	err := s.db.QueryRowContext(ctx, `SELECT jsonb_array_length(o.changes), COALESCE((
		SELECT jsonb_agg(c.value ORDER BY c.ordinality)
		FROM jsonb_array_elements(o.changes) WITH ORDINALITY AS c(value, ordinality)
		WHERE c.ordinality > $3 AND c.ordinality <= $4
	), '[]'::jsonb) FROM storage.drive_operations o JOIN storage.drives d ON d.id=o.drive_id WHERE o.id=$1 AND d.owner_id=$2`, operationID, owner, offset, offset+pageSize).Scan(&out.Total, &changeBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(changeBytes, &out.Items); err != nil {
		return out, err
	}
	return out, nil
}

func (s *Service) DriveHistoryDetail(ctx context.Context, owner uuid.UUID, displayName string, operationID uuid.UUID, source, directory, query string, page, pageSize int) (DriveHistoryDetail, error) {
	out := DriveHistoryDetail{Items: []TreeEntry{}, Changes: []TreeChange{}, Directory: directory, Page: page, PageSize: pageSize}
	if source == "" {
		source = "after"
	}
	if owner == uuid.Nil || (source != "before" && source != "after") || !validTreeDirectory(directory) || len(query) > 512 || page < 1 || pageSize < 1 || pageSize > 100 {
		return out, ErrInvalid
	}
	drive, err := s.EnsureUserDrive(ctx, owner, displayName)
	if err != nil {
		return out, err
	}
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		var operation *DriveHistoryItem
		for i := range s.driveHistory[drive.ID] {
			if s.driveHistory[drive.ID][i].ID == operationID {
				operation = &s.driveHistory[drive.ID][i]
				break
			}
		}
		if operation == nil {
			return out, ErrNotFound
		}
		revision := operation.Revision
		if source == "before" {
			revision--
		}
		all := cloneTree(s.driveSnapshots[drive.ID][revision])
		children, err := ListTreeEntries(all, directory, query)
		if err != nil {
			return out, err
		}
		out.Revision = operation.Revision
		out.Total = len(children)
		start := min((page-1)*pageSize, len(children))
		out.Items = append(out.Items, children[start:min(start+pageSize, len(children))]...)
		out.Changes = pageTreeChanges(operation.changes, out.Items)
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var driveID uuid.UUID
	var changeBytes []byte
	if err := tx.QueryRowContext(ctx, `SELECT drive_id,revision_no,changes FROM storage.drive_operations WHERE id=$1`, operationID).Scan(&driveID, &out.Revision, &changeBytes); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return out, ErrNotFound
		}
		return out, err
	}
	if driveID.String() != drive.ID {
		return out, ErrNotFound
	}
	snapshotRevision := out.Revision
	if source == "before" {
		snapshotRevision--
	}
	if snapshotRevision < 0 {
		return out, ErrNotFound
	}
	var snapshotID uuid.UUID
	if snapshotRevision == 0 && directory != "" {
		return out, ErrNotFound
	}
	if snapshotRevision > 0 {
		if err := tx.QueryRowContext(ctx, `SELECT id FROM storage.drive_operations WHERE drive_id=$1 AND revision_no=$2`, driveID, snapshotRevision).Scan(&snapshotID); err != nil {
			return out, err
		}
		parentExpr := `CASE WHEN position('/' in path)=0 THEN '' ELSE regexp_replace(path,'/[^/]+$','') END`
		filter := parentExpr + `=$2 AND ($3='' OR position(lower($3) in lower(name))>0)`
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM storage.drive_operation_entries WHERE operation_id=$1 AND `+filter, snapshotID, directory, query).Scan(&out.Total); err != nil {
			return out, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT entry_id,path,name,kind,COALESCE(file_id::text,''),size_bytes,created_at,content_type,checksum,implicit
		 FROM storage.drive_operation_entries WHERE operation_id=$1 AND `+filter+
			` ORDER BY CASE kind WHEN 'directory' THEN 0 ELSE 1 END,lower(name),name,entry_id LIMIT $4 OFFSET $5`, snapshotID, directory, query, pageSize, (page-1)*pageSize)
		if err != nil {
			return out, err
		}
		out.Items, err = scanTreeEntries(rows)
		if err != nil {
			return out, err
		}
		if directory != "" {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage.drive_operation_entries WHERE operation_id=$1 AND path=$2 AND kind='directory')`, snapshotID, directory).Scan(&exists); err != nil {
				return out, err
			}
			if !exists {
				return out, ErrNotFound
			}
		}
	}
	if err := json.Unmarshal(changeBytes, &out.Changes); err != nil {
		return out, err
	}
	out.Changes = pageTreeChanges(out.Changes, out.Items)
	return out, tx.Commit()
}

func pageTreeChanges(changes []TreeChange, items []TreeEntry) []TreeChange {
	selected := make(map[string]bool, len(items))
	for _, entry := range items {
		selected[entry.ID] = true
	}
	out := make([]TreeChange, 0)
	for _, change := range changes {
		if change.Before != nil && selected[change.Before.ID] || change.After != nil && selected[change.After.ID] {
			out = append(out, change)
		}
	}
	return out
}

func pathBase(value string) string { return value[strings.LastIndex(value, "/")+1:] }
