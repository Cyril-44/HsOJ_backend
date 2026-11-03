package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

const (
	MaxDriveShareFiles = 500
	MaxDriveShareBytes = int64(200 << 20)
)

type DriveShareEntry struct {
	EntryID   string        `json:"entryId"`
	Path      string        `json:"path"`
	Name      string        `json:"name"`
	Kind      TreeEntryKind `json:"kind"`
	FileCount int           `json:"fileCount"`
}

type DriveShare struct {
	ID               uuid.UUID         `json:"id"`
	URL              string            `json:"url"`
	PasswordRequired bool              `json:"passwordRequired"`
	ExpiresAt        *time.Time        `json:"expiresAt,omitempty"`
	Revoked          bool              `json:"revoked"`
	CreatedAt        time.Time         `json:"createdAt"`
	Entries          []DriveShareEntry `json:"entries"`
}

type DriveSharesPage struct {
	Items    []DriveShare `json:"items"`
	Total    int          `json:"total"`
	Page     int          `json:"page"`
	PageSize int          `json:"pageSize"`
}

type DriveSharePublic struct {
	ID               uuid.UUID  `json:"id"`
	PasswordRequired bool       `json:"passwordRequired"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
	FileCount        int        `json:"fileCount"`
}

type DriveShareFile struct {
	FileID      string
	ArchivePath string
	Name        string
	Size        int64
	ContentType string
	Checksum    string
}

type driveShareState struct {
	Share        DriveShare
	OwnerID      uuid.UUID
	DriveID      uuid.UUID
	CapabilityID uuid.UUID
	PasswordHash []byte
	Files        []DriveShareFile
	Revision     int
	Failed       map[string]shareRateWindow
}

type shareRateWindow struct {
	Started  time.Time
	Attempts int
}

func (s *Service) CreateDriveShare(ctx context.Context, owner uuid.UUID, displayName string, ids []string, password string, expiresAt *time.Time) (DriveShare, error) {
	if owner == uuid.Nil || len(ids) == 0 || len(ids) > MaxDriveUploadFiles || len(password) > 72 || password != "" && (len(password) < 8 || strings.TrimSpace(password) == "") || expiresAt != nil && !expiresAt.After(time.Now().UTC()) {
		return DriveShare{}, ErrInvalid
	}
	var passwordHash []byte
	var err error
	if password != "" {
		passwordHash, err = bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return DriveShare{}, err
		}
	}
	shareID, capabilityID := uuid.New(), uuid.New()
	drive, err := s.EnsureUserDrive(ctx, owner, displayName)
	if err != nil {
		return DriveShare{}, err
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		current := s.drives[drive.ID]
		if current == nil || current.OwnerID != owner.String() {
			return DriveShare{}, ErrNotFound
		}
		roots, err := selectedTreeRoots(s.driveSnapshots[drive.ID][current.RevisionNo], ids)
		if err != nil {
			return DriveShare{}, err
		}
		state, err := buildDriveShare(shareID, capabilityID, owner, uuid.MustParse(drive.ID), roots, s.driveSnapshots[drive.ID][current.RevisionNo], passwordHash, expiresAt, time.Now().UTC())
		if err != nil {
			return DriveShare{}, err
		}
		s.driveShares[shareID.String()] = state
		return state.Share, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return DriveShare{}, err
	}
	defer tx.Rollback()
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision_no FROM storage.drives WHERE id=$1 AND owner_id=$2 FOR UPDATE`, drive.ID, owner).Scan(&revision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DriveShare{}, ErrNotFound
		}
		return DriveShare{}, err
	}
	snapshot, err := s.driveSnapshot(ctx, tx, uuid.MustParse(drive.ID), revision)
	if err != nil {
		return DriveShare{}, err
	}
	roots, err := selectedTreeRoots(snapshot, ids)
	if err != nil {
		return DriveShare{}, err
	}
	state, err := buildDriveShare(shareID, capabilityID, owner, uuid.MustParse(drive.ID), roots, snapshot, passwordHash, expiresAt, time.Now().UTC())
	if err != nil {
		return DriveShare{}, err
	}
	if err := validateDriveFileRefs(ctx, tx, owner, state.treeEntries(snapshot)); err != nil {
		return DriveShare{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_shares(id,capability_id,drive_id,head_revision_no,created_at) VALUES($1,$2,$3,1,$4)`, shareID, capabilityID, drive.ID, state.Share.CreatedAt); err != nil {
		return DriveShare{}, err
	}
	revisionID := uuid.New()
	if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_share_revisions(id,share_id,revision_no,actor_id,password_hash,expires_at,created_at) VALUES($1,$2,1,$3,$4,$5,$6)`, revisionID, shareID, owner, string(passwordHash), expiresAt, state.Share.CreatedAt); err != nil {
		return DriveShare{}, err
	}
	if err := insertShareSelections(ctx, tx, revisionID, state.Share.Entries); err != nil {
		return DriveShare{}, err
	}
	if err := insertShareFiles(ctx, tx, revisionID, state.Files); err != nil {
		return DriveShare{}, err
	}
	detail, _ := json.Marshal(map[string]any{"passwordRequired": len(passwordHash) > 0, "entryCount": len(state.Share.Entries), "fileCount": len(state.Files), "expiresAt": expiresAt})
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,detail) VALUES($1,'user','drive_share_create',$2,'storage.drive_shares',$3,'create personal file share',$4)`, uuid.New(), owner, drive.ID, detail); err != nil {
		return DriveShare{}, err
	}
	if err := tx.Commit(); err != nil {
		return DriveShare{}, err
	}
	return state.Share, nil
}

func buildDriveShare(shareID, capabilityID, ownerID, driveID uuid.UUID, roots, snapshot []TreeEntry, passwordHash []byte, expiresAt *time.Time, now time.Time) (*driveShareState, error) {
	selection := make([]DriveShareEntry, 0, len(roots))
	files := make([]DriveShareFile, 0)
	var total int64
	seen := map[string]bool{}
	for _, root := range roots {
		fileCount := 0
		for _, entry := range subtreeFor(snapshot, root) {
			if entry.Kind != TreeFile {
				continue
			}
			fileCount++
			if seen[entry.Path] {
				continue
			}
			seen[entry.Path] = true
			total += entry.Size
			if total > MaxDriveShareBytes || len(files) >= MaxDriveShareFiles {
				return nil, ErrShareLimit
			}
			files = append(files, DriveShareFile{FileID: entry.FileID, ArchivePath: entry.Path, Name: entry.Name, Size: entry.Size, ContentType: entry.ContentType, Checksum: entry.Checksum})
		}
		if fileCount == 0 {
			return nil, ErrInvalid
		}
		selection = append(selection, DriveShareEntry{EntryID: root.ID, Path: root.Path, Name: root.Name, Kind: root.Kind, FileCount: fileCount})
	}
	if len(files) == 0 {
		return nil, ErrInvalid
	}
	sort.Slice(selection, func(i, j int) bool { return selection[i].Path < selection[j].Path })
	sort.Slice(files, func(i, j int) bool { return files[i].ArchivePath < files[j].ArchivePath })
	share := DriveShare{ID: shareID, URL: "/file-shares/" + capabilityID.String(), PasswordRequired: len(passwordHash) != 0, ExpiresAt: expiresAt, CreatedAt: now, Entries: selection}
	return &driveShareState{Share: share, OwnerID: ownerID, DriveID: driveID, CapabilityID: capabilityID, PasswordHash: append([]byte(nil), passwordHash...), Files: files, Revision: 1, Failed: map[string]shareRateWindow{}}, nil
}

func (state *driveShareState) treeEntries(snapshot []TreeEntry) []TreeEntry {
	if state == nil {
		return nil
	}
	selected := map[string]bool{}
	for _, item := range state.Share.Entries {
		selected[item.EntryID] = true
	}
	out := make([]TreeEntry, 0)
	for _, entry := range snapshot {
		if selected[entry.ID] {
			out = append(out, entry)
			continue
		}
		for _, selectedEntry := range state.Share.Entries {
			if selectedEntry.Kind == TreeDirectory && pathContains(selectedEntry.Path, entry.Path) {
				out = append(out, entry)
				break
			}
		}
	}
	return out
}

func insertShareSelections(ctx context.Context, tx *sql.Tx, revisionID uuid.UUID, entries []DriveShareEntry) error {
	for i, entry := range entries {
		if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_share_revision_selections(revision_id,ordinal,entry_id,path,name,kind,file_count) VALUES($1,$2,$3,$4,$5,$6,$7)`, revisionID, i+1, entry.EntryID, entry.Path, entry.Name, entry.Kind, entry.FileCount); err != nil {
			return err
		}
	}
	return nil
}

func insertShareFiles(ctx context.Context, tx *sql.Tx, revisionID uuid.UUID, files []DriveShareFile) error {
	type fileValue struct {
		Ordinal     int    `json:"ordinal"`
		FileID      string `json:"file_id"`
		ArchivePath string `json:"archive_path"`
		Name        string `json:"name"`
		Size        int64  `json:"size_bytes"`
		ContentType string `json:"content_type"`
		Checksum    string `json:"checksum"`
	}
	values := make([]fileValue, 0, len(files))
	for index, file := range files {
		values = append(values, fileValue{index + 1, file.FileID, file.ArchivePath, file.Name, file.Size, file.ContentType, file.Checksum})
	}
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO storage.drive_share_revision_entries(revision_id,ordinal,file_id,archive_path,name,size_bytes,content_type,checksum)
	 SELECT $1,x.ordinal,x.file_id,x.archive_path,x.name,x.size_bytes,x.content_type,x.checksum
	 FROM jsonb_to_recordset($2::jsonb) AS x(ordinal integer,file_id uuid,archive_path text,name text,size_bytes bigint,content_type text,checksum text)`, revisionID, data)
	return err
}

func (s *Service) ListDriveShares(ctx context.Context, owner uuid.UUID, displayName, query, entryID string, page, pageSize int) (DriveSharesPage, error) {
	out := DriveSharesPage{Items: []DriveShare{}, Page: page, PageSize: pageSize}
	if owner == uuid.Nil || page < 1 || pageSize < 1 || pageSize > 100 || len(query) > 512 || len(entryID) > 255 {
		return out, ErrInvalid
	}
	drive, err := s.EnsureUserDrive(ctx, owner, displayName)
	if err != nil {
		return out, err
	}
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		all := make([]DriveShare, 0)
		for _, state := range s.driveShares {
			if state == nil || state.Share.ID == uuid.Nil || state.OwnerID != owner || state.DriveID.String() != drive.ID {
				continue
			}
			if entryID != "" {
				match := false
				for _, entry := range state.Share.Entries {
					match = match || entry.EntryID == entryID
				}
				if !match {
					continue
				}
			}
			if query != "" {
				match := false
				for _, entry := range state.Share.Entries {
					match = match || strings.Contains(strings.ToLower(entry.Name+" "+entry.Path), strings.ToLower(query))
				}
				if !match {
					continue
				}
			}
			all = append(all, state.Share)
		}
		sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.After(all[j].CreatedAt) })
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
	filter := `($2='' OR EXISTS(SELECT 1 FROM storage.drive_share_revision_selections x WHERE x.revision_id=latest.id AND position(lower($2) in lower(x.name||' '||x.path))>0)) AND ($3='' OR EXISTS(SELECT 1 FROM storage.drive_share_revision_selections x WHERE x.revision_id=latest.id AND x.entry_id=$3))`
	if err := tx.QueryRowContext(ctx, `WITH latest AS (SELECT DISTINCT ON(share_id) id,share_id FROM storage.drive_share_revisions ORDER BY share_id,revision_no DESC)
	 SELECT count(*) FROM storage.drive_shares s JOIN latest ON latest.share_id=s.id JOIN storage.drives d ON d.id=s.drive_id
	 WHERE d.owner_id=$1 AND `+filter, owner, query, entryID).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `WITH latest AS (SELECT DISTINCT ON(share_id) id,share_id,expires_at,revoked_at,password_hash FROM storage.drive_share_revisions ORDER BY share_id,revision_no DESC)
	 SELECT s.id,s.capability_id,latest.password_hash<>'',latest.expires_at,latest.revoked_at IS NOT NULL,s.created_at,latest.id
	 FROM storage.drive_shares s JOIN latest ON latest.share_id=s.id JOIN storage.drives d ON d.id=s.drive_id
	 WHERE d.owner_id=$1 AND `+filter+` ORDER BY s.created_at DESC,s.id LIMIT $4 OFFSET $5`, owner, query, entryID, pageSize, (page-1)*pageSize)
	if err != nil {
		return out, err
	}
	type row struct {
		share      DriveShare
		capability uuid.UUID
		revisionID uuid.UUID
	}
	selected := make([]row, 0)
	revisionIDs := make([]uuid.UUID, 0)
	for rows.Next() {
		var item row
		var expires sql.NullTime
		var isRevoked bool
		if err := rows.Scan(&item.share.ID, &item.capability, &item.share.PasswordRequired, &expires, &isRevoked, &item.share.CreatedAt, &item.revisionID); err != nil {
			rows.Close()
			return out, err
		}
		if expires.Valid {
			value := expires.Time
			item.share.ExpiresAt = &value
		}
		item.share.Revoked = isRevoked
		item.share.URL = "/file-shares/" + item.capability.String()
		item.share.Entries = []DriveShareEntry{}
		selected = append(selected, item)
		revisionIDs = append(revisionIDs, item.revisionID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	if len(revisionIDs) > 0 {
		selectionRows, err := tx.QueryContext(ctx, `SELECT revision_id,entry_id,path,name,kind,file_count FROM storage.drive_share_revision_selections WHERE revision_id=ANY($1::uuid[]) ORDER BY ordinal`, revisionIDs)
		if err != nil {
			return out, err
		}
		byRevision := make(map[uuid.UUID]int, len(selected))
		for i := range selected {
			byRevision[selected[i].revisionID] = i
		}
		for selectionRows.Next() {
			var revisionID uuid.UUID
			var entry DriveShareEntry
			if err := selectionRows.Scan(&revisionID, &entry.EntryID, &entry.Path, &entry.Name, &entry.Kind, &entry.FileCount); err != nil {
				selectionRows.Close()
				return out, err
			}
			if i, ok := byRevision[revisionID]; ok {
				selected[i].share.Entries = append(selected[i].share.Entries, entry)
			}
		}
		if err := selectionRows.Err(); err != nil {
			selectionRows.Close()
			return out, err
		}
		selectionRows.Close()
	}
	for _, item := range selected {
		out.Items = append(out.Items, item.share)
	}
	return out, tx.Commit()
}

func (s *Service) RevokeDriveShare(ctx context.Context, owner, shareID uuid.UUID, reason string) error {
	return s.SetDriveShareRevoked(ctx, owner, shareID, true, reason)
}

func (s *Service) SetDriveShareRevoked(ctx context.Context, owner, shareID uuid.UUID, revokedValue bool, reason string) error {
	if owner == uuid.Nil || shareID == uuid.Nil || len(reason) > 2048 {
		return ErrInvalid
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		state := s.driveShares[shareID.String()]
		if state == nil || state.OwnerID != owner {
			return ErrNotFound
		}
		if state.Share.Revoked == revokedValue {
			return nil
		}
		state.Revision++
		state.Share.Revoked = revokedValue
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var driveID uuid.UUID
	var revision int
	if err := tx.QueryRowContext(ctx, `SELECT s.drive_id,s.head_revision_no FROM storage.drive_shares s JOIN storage.drives d ON d.id=s.drive_id WHERE s.id=$1 AND d.owner_id=$2 FOR UPDATE OF s`, shareID, owner).Scan(&driveID, &revision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	var currentRevisionID uuid.UUID
	var passwordHash string
	var expires sql.NullTime
	var revoked sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT id,password_hash,expires_at,revoked_at FROM storage.drive_share_revisions WHERE share_id=$1 AND revision_no=$2`, shareID, revision).Scan(&currentRevisionID, &passwordHash, &expires, &revoked); err != nil {
		return err
	}
	if revoked.Valid == revokedValue {
		return tx.Commit()
	}
	now := time.Now().UTC()
	var revokedAt any
	if revokedValue {
		revokedAt = now
	}
	nextRevision := revision + 1
	newRevisionID := uuid.New()
	if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_share_revisions(id,share_id,revision_no,actor_id,password_hash,expires_at,revoked_at,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, newRevisionID, shareID, nextRevision, owner, passwordHash, nullableTime(expires), revokedAt, reason, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_share_revision_entries(revision_id,ordinal,file_id,archive_path,name,size_bytes,content_type,checksum) SELECT $1,ordinal,file_id,archive_path,name,size_bytes,content_type,checksum FROM storage.drive_share_revision_entries WHERE revision_id=$2`, newRevisionID, currentRevisionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_share_revision_selections(revision_id,ordinal,entry_id,path,name,kind,file_count) SELECT $1,ordinal,entry_id,path,name,kind,file_count FROM storage.drive_share_revision_selections WHERE revision_id=$2`, newRevisionID, currentRevisionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE storage.drive_shares SET head_revision_no=$2 WHERE id=$1`, shareID, nextRevision); err != nil {
		return err
	}
	detail, _ := json.Marshal(map[string]any{"revoked": revokedValue, "reason": reason})
	action, summary := "drive_share_revoke", "revoke personal file share"
	if !revokedValue {
		action, summary = "drive_share_enable", "enable personal file share"
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) VALUES($1,'user',$2,$3,'storage.drive_shares',$4,$5,$6,$7)`, uuid.New(), action, owner, driveID, summary, reason, detail); err != nil {
		return err
	}
	return tx.Commit()
}

func nullableTime(value sql.NullTime) any {
	if value.Valid {
		return value.Time
	}
	return nil
}

func (s *Service) DriveSharePublic(ctx context.Context, capabilityID uuid.UUID) (DriveSharePublic, error) {
	if capabilityID == uuid.Nil {
		return DriveSharePublic{}, ErrNotFound
	}
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		for _, state := range s.driveShares {
			if state.CapabilityID == capabilityID && !state.Share.Revoked && (state.Share.ExpiresAt == nil || state.Share.ExpiresAt.After(time.Now().UTC())) {
				return DriveSharePublic{ID: state.Share.ID, PasswordRequired: len(state.PasswordHash) > 0, ExpiresAt: state.Share.ExpiresAt, FileCount: len(state.Files)}, nil
			}
		}
		return DriveSharePublic{}, ErrNotFound
	}
	var out DriveSharePublic
	var expires sql.NullTime
	var revoked sql.NullTime
	var passwordRequired bool
	err := s.db.QueryRowContext(ctx, `SELECT s.id,r.password_hash<>'',r.expires_at,r.revoked_at,count(e.ordinal)::int FROM storage.drive_shares s JOIN storage.drive_share_revisions r ON r.share_id=s.id AND r.revision_no=s.head_revision_no LEFT JOIN storage.drive_share_revision_entries e ON e.revision_id=r.id WHERE s.capability_id=$1 GROUP BY s.id,r.password_hash,r.expires_at,r.revoked_at`, capabilityID).Scan(&out.ID, &passwordRequired, &expires, &revoked, &out.FileCount)
	if errors.Is(err, sql.ErrNoRows) {
		return DriveSharePublic{}, ErrNotFound
	}
	if err != nil {
		return DriveSharePublic{}, err
	}
	if revoked.Valid || expires.Valid && !expires.Time.After(time.Now().UTC()) {
		return DriveSharePublic{}, ErrNotFound
	}
	out.PasswordRequired = passwordRequired
	if expires.Valid {
		value := expires.Time
		out.ExpiresAt = &value
	}
	return out, nil
}

func (s *Service) DriveShareDownload(ctx context.Context, capabilityID uuid.UUID, password, clientKey string) ([]DriveShareFile, error) {
	if capabilityID == uuid.Nil || len(password) > 72 || len(clientKey) > 128 {
		return nil, ErrInvalid
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, state := range s.driveShares {
			if state.CapabilityID != capabilityID {
				continue
			}
			if state.Share.Revoked || state.Share.ExpiresAt != nil && !state.Share.ExpiresAt.After(time.Now().UTC()) {
				return nil, ErrNotFound
			}
			if len(state.PasswordHash) > 0 && !sharePasswordAllowed(state, clientKey, time.Now().UTC()) {
				return nil, ErrShareRateLimited
			}
			if len(state.PasswordHash) > 0 && bcrypt.CompareHashAndPassword(state.PasswordHash, []byte(password)) != nil {
				recordShareFailure(state, clientKey, time.Now().UTC())
				return nil, ErrSharePassword
			}
			return append([]DriveShareFile(nil), state.Files...), nil
		}
		return nil, ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var shareID, revisionID uuid.UUID
	var passwordHash string
	var expires, revoked sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT s.id,r.id,r.password_hash,r.expires_at,r.revoked_at FROM storage.drive_shares s JOIN storage.drive_share_revisions r ON r.share_id=s.id AND r.revision_no=s.head_revision_no WHERE s.capability_id=$1 FOR UPDATE OF s`, capabilityID).Scan(&shareID, &revisionID, &passwordHash, &expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if revoked.Valid || expires.Valid && !expires.Time.After(time.Now().UTC()) {
		return nil, ErrNotFound
	}
	if passwordHash != "" {
		allowed, err := s.shareAttemptAllowed(ctx, tx, shareID, clientKey)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, ErrShareRateLimited
		}
		if bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(password)) != nil {
			if err := s.recordShareFailure(ctx, tx, shareID, clientKey); err != nil {
				return nil, err
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return nil, ErrSharePassword
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT file_id::text,archive_path,name,size_bytes,content_type,checksum FROM storage.drive_share_revision_entries WHERE revision_id=$1 ORDER BY ordinal`, revisionID)
	if err != nil {
		return nil, err
	}
	files := make([]DriveShareFile, 0)
	for rows.Next() {
		var file DriveShareFile
		if err := rows.Scan(&file.FileID, &file.ArchivePath, &file.Name, &file.Size, &file.ContentType, &file.Checksum); err != nil {
			rows.Close()
			return nil, err
		}
		files = append(files, file)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return files, nil
}

func sharePasswordAllowed(state *driveShareState, key string, now time.Time) bool {
	client := state.Failed[key]
	global := state.Failed["global"]
	return (client.Started.IsZero() || now.Sub(client.Started) >= time.Hour || client.Attempts < 10) && (global.Started.IsZero() || now.Sub(global.Started) >= time.Hour || global.Attempts < 100)
}
func recordShareFailure(state *driveShareState, key string, now time.Time) {
	for _, k := range []string{key, "global"} {
		window := state.Failed[k]
		if window.Started.IsZero() || now.Sub(window.Started) >= time.Hour {
			window = shareRateWindow{Started: now}
		}
		window.Attempts++
		state.Failed[k] = window
	}
}
func (s *Service) shareAttemptAllowed(ctx context.Context, tx *sql.Tx, shareID uuid.UUID, key string) (bool, error) {
	var clientAttempts, globalAttempts int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(failed_attempts) FILTER(WHERE client_key=$2 AND window_started_at>now()-interval '1 hour'),0),COALESCE(max(failed_attempts) FILTER(WHERE client_key='global' AND window_started_at>now()-interval '1 hour'),0) FROM storage.drive_share_rate_limits WHERE share_id=$1`, shareID, key).Scan(&clientAttempts, &globalAttempts)
	return clientAttempts < 10 && globalAttempts < 100, err
}
func (s *Service) recordShareFailure(ctx context.Context, tx *sql.Tx, shareID uuid.UUID, key string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_share_rate_limits(share_id,client_key,window_started_at,failed_attempts) VALUES($1,$2,now(),1) ON CONFLICT(share_id,client_key) DO UPDATE SET failed_attempts=CASE WHEN storage.drive_share_rate_limits.window_started_at<=now()-interval '1 hour' THEN 1 ELSE storage.drive_share_rate_limits.failed_attempts+1 END,window_started_at=CASE WHEN storage.drive_share_rate_limits.window_started_at<=now()-interval '1 hour' THEN now() ELSE storage.drive_share_rate_limits.window_started_at END`, shareID, key)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO storage.drive_share_rate_limits(share_id,client_key,window_started_at,failed_attempts) VALUES($1,'global',now(),1) ON CONFLICT(share_id,client_key) DO UPDATE SET failed_attempts=CASE WHEN storage.drive_share_rate_limits.window_started_at<=now()-interval '1 hour' THEN 1 ELSE storage.drive_share_rate_limits.failed_attempts+1 END,window_started_at=CASE WHEN storage.drive_share_rate_limits.window_started_at<=now()-interval '1 hour' THEN now() ELSE storage.drive_share_rate_limits.window_started_at END`, shareID)
	return err
}
