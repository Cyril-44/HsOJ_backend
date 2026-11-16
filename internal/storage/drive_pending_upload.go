package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

const drivePendingUploadTTL = 24 * time.Hour

type pendingDriveUpload struct {
	Owner            uuid.UUID
	ID               uuid.UUID
	ExpectedRevision int64
	Fingerprint      string
	Directory        string
	Entries          []TreeEntry
	Records          []FileRecord
	Expires          time.Time
	TerminalHash     string
	TerminalResult   DriveMutationResult
}

func (s *Service) ApplyPendingDriveUpload(ctx context.Context, owner uuid.UUID, displayName string, operationID uuid.UUID, choices []DriveUploadChoice) (DriveMutationResult, *DriveUploadConflict, error) {
	p, err := s.PendingDriveUpload(ctx, owner, operationID)
	if err != nil {
		return DriveMutationResult{}, nil, err
	}
	encoded, _ := json.Marshal(choices)
	sum := sha256.Sum256(encoded)
	hash := hex.EncodeToString(sum[:])
	drive, err := s.EnsureUserDrive(ctx, owner, displayName)
	if err != nil {
		return DriveMutationResult{}, nil, err
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		key := owner.String() + ":" + operationID.String()
		live := s.drivePendingUploads[key]
		if live.TerminalHash != "" {
			if live.TerminalHash != hash {
				return DriveMutationResult{}, nil, ErrDriveOperationConflict
			}
			return live.TerminalResult, nil, nil
		}
		currentDrive := s.drives[drive.ID]
		if currentDrive == nil || currentDrive.OwnerID != owner.String() {
			return DriveMutationResult{}, nil, ErrNotFound
		}
		current := cloneTree(s.driveSnapshots[drive.ID][currentDrive.RevisionNo])
		additions := make([]TreeEntry, len(p.Entries))
		for i, e := range p.Entries {
			additions[i] = e
			additions[i].Path = e.Path
			additions[i].Name = e.Name
		}
		plan, conflict, err := planDriveUpload(current, p.Directory, additions, choices, uuid.NewString, time.Now().UTC())
		if err != nil || conflict != nil {
			return DriveMutationResult{}, conflict, err
		}
		materializeDriveDirectoryIDs(&plan, current)
		result := DriveMutationResult{Revision: currentDrive.RevisionNo}
		if len(plan.Changes) > 0 {
			keep := map[string]bool{}
			for _, e := range plan.Entries {
				if e.Kind == TreeFile {
					keep[e.FileID] = true
				}
			}
			for i := range p.Records {
				if keep[p.Records[i].ID] {
					record := p.Records[i]
					s.files[record.ID] = &record
				}
			}
			next := currentDrive.RevisionNo + 1
			currentDrive.RevisionNo = next
			s.driveSnapshots[drive.ID][next] = cloneTree(plan.Entries)
			s.driveHistory[drive.ID] = append(s.driveHistory[drive.ID], DriveHistoryItem{ID: operationID, Revision: next, Action: "upload", ActorID: owner, CreatedAt: time.Now().UTC(), ChangeCount: len(plan.Changes), FileCount: countTreeFiles(plan.Entries), changes: append([]TreeChange(nil), plan.Changes...), driveID: uuid.MustParse(drive.ID), requestHash: hash})
			result = DriveMutationResult{Revision: next, Items: changedAfterEntries(plan.Changes)}
		}
		live.TerminalHash = hash
		live.TerminalResult = result
		live.Entries = nil
		live.Records = nil
		s.drivePendingUploads[key] = live
		return result, nil, nil
	}
	// In PostgreSQL, serialize resolution and publish files, history, snapshot,
	// head, and terminal replay state in one transaction.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return DriveMutationResult{}, nil, err
	}
	defer tx.Rollback()
	var head int64
	if err = tx.QueryRowContext(ctx, `SELECT revision_no FROM storage.drives WHERE id=$1 AND owner_id=$2 FOR UPDATE`, drive.ID, owner).Scan(&head); err != nil {
		return DriveMutationResult{}, nil, err
	}
	if p.ExpectedRevision > head {
		return DriveMutationResult{}, nil, ErrDriveRevisionConflict
	}
	var terminalHash sql.NullString
	var terminalJSON []byte
	var entriesJSON, filesJSON []byte
	err = tx.QueryRowContext(ctx, `SELECT terminal_hash,terminal_result,entries,files FROM storage.drive_pending_uploads WHERE owner_id=$1 AND operation_id=$2 AND (expires_at>now() OR terminal_hash IS NOT NULL) FOR UPDATE`, owner, operationID).Scan(&terminalHash, &terminalJSON, &entriesJSON, &filesJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return DriveMutationResult{}, nil, ErrNotFound
	}
	if err != nil {
		return DriveMutationResult{}, nil, err
	}
	if terminalHash.Valid {
		if terminalHash.String != hash {
			return DriveMutationResult{}, nil, ErrDriveOperationConflict
		}
		var result DriveMutationResult
		if err = json.Unmarshal(terminalJSON, &result); err != nil {
			return DriveMutationResult{}, nil, err
		}
		return result, nil, tx.Commit()
	}
	var priorActor uuid.UUID
	err = tx.QueryRowContext(ctx, `SELECT actor_id FROM storage.drive_operations WHERE id=$1`, operationID).Scan(&priorActor)
	if err == nil {
		return DriveMutationResult{}, nil, ErrDriveOperationConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return DriveMutationResult{}, nil, err
	}
	var entries []TreeEntry
	var records []FileRecord
	if err = json.Unmarshal(entriesJSON, &entries); err != nil {
		return DriveMutationResult{}, nil, err
	}
	if err = json.Unmarshal(filesJSON, &records); err != nil {
		return DriveMutationResult{}, nil, err
	}
	current, err := s.driveSnapshot(ctx, tx, uuid.MustParse(drive.ID), head)
	if err != nil {
		return DriveMutationResult{}, nil, err
	}
	plan, conflict, err := planDriveUpload(current, p.Directory, entries, choices, uuid.NewString, time.Now().UTC())
	if err != nil || conflict != nil {
		return DriveMutationResult{}, conflict, err
	}
	materializeDriveDirectoryIDs(&plan, current)
	result := DriveMutationResult{Revision: head}
	if len(plan.Changes) > 0 {
		keep := map[string]bool{}
		for _, e := range plan.Entries {
			if e.Kind == TreeFile {
				keep[e.FileID] = true
			}
		}
		for _, record := range records {
			if keep[record.ID] {
				if err = insertFile(ctx, tx, record); err != nil {
					return DriveMutationResult{}, nil, err
				}
			}
		}
		if err = validateDriveFileRefs(ctx, tx, owner, plan.Entries); err != nil {
			return DriveMutationResult{}, nil, err
		}
		next := head + 1
		changeBytes, _ := json.Marshal(plan.Changes)
		if _, err = tx.ExecContext(ctx, `INSERT INTO storage.drive_operations(id,drive_id,revision_no,action,actor_id,reason,request_hash,change_count,file_count,changes,created_at) VALUES($1,$2,$3,'upload',$4,'',$5,$6,$7,$8,now())`, operationID, drive.ID, next, owner, hash, len(plan.Changes), countTreeFiles(plan.Entries), changeBytes); err != nil {
			return DriveMutationResult{}, nil, err
		}
		if err = insertDriveSnapshot(ctx, tx, operationID, plan.Entries); err != nil {
			return DriveMutationResult{}, nil, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE storage.drives SET revision_no=$2 WHERE id=$1`, drive.ID, next); err != nil {
			return DriveMutationResult{}, nil, err
		}
		detail, _ := json.Marshal(map[string]any{"operationId": operationID, "revision": next, "changeCount": len(plan.Changes), "fileCount": countTreeFiles(plan.Entries)})
		if _, err = tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) VALUES($1,'user','drive_upload',$2,'storage.drives',$3,'upload personal drive files','',$4)`, uuid.New(), owner, drive.ID, detail); err != nil {
			return DriveMutationResult{}, nil, err
		}
		result = DriveMutationResult{Revision: next, Items: changedAfterEntries(plan.Changes)}
	}
	resultJSON, _ := json.Marshal(result)
	if _, err = tx.ExecContext(ctx, `UPDATE storage.drive_pending_uploads SET terminal_hash=$3,terminal_result=$4,entries='[]'::jsonb,files='[]'::jsonb WHERE owner_id=$1 AND operation_id=$2`, owner, operationID, hash, resultJSON); err != nil {
		return DriveMutationResult{}, nil, err
	}
	if err = tx.Commit(); err != nil {
		return DriveMutationResult{}, nil, err
	}
	return result, nil, nil
}

// StageDriveUpload retains only immutable object references and upload metadata.
// It never stores or copies file bodies. Production uses PostgreSQL; the
// in-memory implementation is restricted to isolated service fixtures.
func (s *Service) StageDriveUpload(ctx context.Context, owner, operationID uuid.UUID, expectedRevision int64, directory string, entries []TreeEntry, records []FileRecord) error {
	if owner == uuid.Nil || operationID == uuid.Nil || expectedRevision < 0 || !validTreeDirectory(directory) || len(entries) == 0 || len(entries) != len(records) || len(entries) > MaxDriveUploadFiles {
		return ErrInvalid
	}
	for i := range records {
		if records[i].OwnerID != owner || records[i].Category != UserData || records[i].ObjectKey != records[i].ID || records[i].ID != entries[i].FileID {
			return ErrInvalid
		}
	}
	fingerprint := pendingUploadFingerprint(expectedRevision, directory, entries, records)
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		key := owner.String() + ":" + operationID.String()
		if prev, ok := s.drivePendingUploads[key]; ok && (prev.Expires.After(time.Now()) || prev.TerminalHash != "") {
			if prev.Fingerprint != fingerprint {
				return ErrDriveOperationConflict
			}
			return nil // retry reuses the first operation's immutable object references
		}
		for _, operations := range s.driveHistory {
			for _, operation := range operations {
				if operation.ID == operationID {
					return ErrDriveOperationConflict
				}
			}
		}
		s.drivePendingUploads[key] = pendingDriveUpload{Owner: owner, ID: operationID, ExpectedRevision: expectedRevision, Fingerprint: fingerprint, Directory: directory, Entries: cloneTree(entries), Records: append([]FileRecord(nil), records...), Expires: time.Now().Add(drivePendingUploadTTL)}
		return nil
	}
	entriesJSON, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	recordsJSON, err := json.Marshal(records)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var driveID uuid.UUID
	if err = tx.QueryRowContext(ctx, `SELECT id FROM storage.drives WHERE owner_id=$1 FOR UPDATE`, owner).Scan(&driveID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM storage.drive_pending_uploads WHERE owner_id=$1 AND expires_at<=now() AND terminal_hash IS NULL`, owner); err != nil {
		return err
	}
	var pendingOwner uuid.UUID
	var pendingFingerprint string
	err = tx.QueryRowContext(ctx, `SELECT owner_id,fingerprint FROM storage.drive_pending_uploads WHERE operation_id=$1`, operationID).Scan(&pendingOwner, &pendingFingerprint)
	if err == nil {
		if pendingOwner != owner || pendingFingerprint != fingerprint {
			return ErrDriveOperationConflict
		}
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var priorActor uuid.UUID
	err = tx.QueryRowContext(ctx, `SELECT actor_id FROM storage.drive_operations WHERE id=$1`, operationID).Scan(&priorActor)
	if err == nil {
		return ErrDriveOperationConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO storage.drive_pending_uploads(operation_id,owner_id,expected_revision,fingerprint,directory_path,entries,files,expires_at)
	 VALUES($1,$2,$3,$4,$5,$6,$7,now()+interval '24 hours') ON CONFLICT(operation_id) DO NOTHING`, operationID, owner, expectedRevision, fingerprint, directory, entriesJSON, recordsJSON); err != nil {
		return err
	}
	var storedOwner uuid.UUID
	var storedFingerprint string
	if err = tx.QueryRowContext(ctx, `SELECT owner_id,fingerprint FROM storage.drive_pending_uploads WHERE operation_id=$1`, operationID).Scan(&storedOwner, &storedFingerprint); err != nil {
		return err
	}
	if storedOwner != owner || storedFingerprint != fingerprint {
		return ErrDriveOperationConflict
	}
	return tx.Commit()
}

func pendingUploadFingerprint(expected int64, directory string, entries []TreeEntry, records []FileRecord) string {
	type item struct {
		Path, Name, ContentType, Checksum string
		Size                              int64
	}
	ordered := make([]item, len(entries))
	for i, e := range entries {
		ordered[i] = item{Path: e.Path, Name: e.Name, ContentType: records[i].ContentType, Checksum: records[i].Checksum, Size: records[i].Size}
	}
	data, _ := json.Marshal(struct {
		Expected  int64
		Directory string
		Items     []item
	}{expected, directory, ordered})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *Service) PendingDriveUpload(ctx context.Context, owner, operationID uuid.UUID) (pendingDriveUpload, error) {
	if owner == uuid.Nil || operationID == uuid.Nil {
		return pendingDriveUpload{}, ErrInvalid
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		key := owner.String() + ":" + operationID.String()
		p, ok := s.drivePendingUploads[key]
		if !ok || (!p.Expires.After(time.Now()) && p.TerminalHash == "") {
			delete(s.drivePendingUploads, key)
			return pendingDriveUpload{}, ErrNotFound
		}
		p.Entries = cloneTree(p.Entries)
		p.Records = append([]FileRecord(nil), p.Records...)
		return p, nil
	}
	var p pendingDriveUpload
	p.Owner = owner
	p.ID = operationID
	var entriesJSON, recordsJSON []byte
	var terminalHash sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT expected_revision,directory_path,entries,files,expires_at,terminal_hash FROM storage.drive_pending_uploads WHERE owner_id=$1 AND operation_id=$2 AND (expires_at>now() OR terminal_hash IS NOT NULL)`, owner, operationID).Scan(&p.ExpectedRevision, &p.Directory, &entriesJSON, &recordsJSON, &p.Expires, &terminalHash)
	if errors.Is(err, sql.ErrNoRows) {
		return pendingDriveUpload{}, ErrNotFound
	}
	if err != nil {
		return pendingDriveUpload{}, err
	}
	if err = json.Unmarshal(entriesJSON, &p.Entries); err != nil {
		return pendingDriveUpload{}, err
	}
	if err = json.Unmarshal(recordsJSON, &p.Records); err != nil {
		return pendingDriveUpload{}, err
	}
	if terminalHash.Valid {
		p.TerminalHash = terminalHash.String
	}
	return p, nil
}
