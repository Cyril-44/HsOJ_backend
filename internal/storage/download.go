package storage

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
)

// DownloadPolicy is immutable. Restoring a previous value appends a revision.
type DownloadPolicy struct {
	RevisionNo int       `json:"revisionNo"`
	Allowed    bool      `json:"allowed"`
	ChangedBy  uuid.UUID `json:"changedBy"`
	Reason     string    `json:"reason"`
	CreatedAt  time.Time `json:"createdAt"`
}

func (s *Service) Record(fileID string) (FileRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f := s.files[fileID]
	if f == nil || f.Deleted {
		return FileRecord{}, ErrNotFound
	}
	return *f, nil
}

// AuthorizeDownload checks stored metadata, never a caller-supplied category.
// The API also checks visibility of a testdata file's associated problem.
func (s *Service) AuthorizeDownload(actor uuid.UUID, fileID string) (FileRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if actor == uuid.Nil {
		return FileRecord{}, ErrForbidden
	}
	f := s.files[fileID]
	if f == nil || f.Deleted {
		return FileRecord{}, ErrNotFound
	}
	switch f.Category {
	case Assets:
	case UserData:
		if f.OwnerID != actor {
			return FileRecord{}, ErrForbidden
		}
	case TestData:
		policies := s.policies[fileID]
		if len(policies) == 0 || !policies[len(policies)-1].Allowed {
			return FileRecord{}, ErrForbidden
		}
	default:
		return FileRecord{}, ErrForbidden
	}
	return *f, nil
}

func (s *Service) DownloadPolicies(fileID string) ([]DownloadPolicy, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f := s.files[fileID]
	if f == nil || f.Deleted {
		return nil, ErrNotFound
	}
	if f.Category != TestData {
		return nil, ErrInvalid
	}
	return append([]DownloadPolicy{}, s.policies[fileID]...), nil
}

// SetDownloadPolicy is an internal operation; API callers must first pass the
// associated problem's management permission check.
func (s *Service) SetDownloadPolicy(ctx context.Context, actor uuid.UUID, fileID string, allowed bool, reason string) (DownloadPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[fileID]
	if f == nil || f.Deleted {
		return DownloadPolicy{}, ErrNotFound
	}
	reason = strings.TrimSpace(reason)
	if f.Category != TestData || actor == uuid.Nil || reason == "" || len(reason) > 2048 {
		return DownloadPolicy{}, ErrInvalid
	}
	p := DownloadPolicy{RevisionNo: len(s.policies[fileID]) + 1, Allowed: allowed, ChangedBy: actor, Reason: reason, CreatedAt: time.Now().UTC()}
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `INSERT INTO storage.testdata_download_policies (file_id,revision_no,allowed,changed_by,reason,created_at) VALUES ($1,$2,$3,$4,$5,$6)`, fileID, p.RevisionNo, p.Allowed, p.ChangedBy, p.Reason, p.CreatedAt)
		if err != nil {
			return DownloadPolicy{}, err
		}
	}
	s.policies[fileID] = append(s.policies[fileID], p)
	return p, nil
}

func (s *Service) loadPolicies(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT file_id::text,revision_no,allowed,changed_by,reason,created_at FROM storage.testdata_download_policies ORDER BY revision_no`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var p DownloadPolicy
		if err := rows.Scan(&id, &p.RevisionNo, &p.Allowed, &p.ChangedBy, &p.Reason, &p.CreatedAt); err != nil {
			return err
		}
		s.policies[id] = append(s.policies[id], p)
	}
	return rows.Err()
}

func (s *Service) persistVersion(ctx context.Context, node DriveNode, record FileRecord, initial bool) error {
	if s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if initial {
		_, err = tx.ExecContext(ctx, `INSERT INTO storage.drive_nodes(id,drive_id,file_id,name,updated_at) VALUES($1,$2,$3,$4,$5)`, node.ID, node.DriveID, node.FileID, node.Name, node.UpdatedAt)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE storage.drive_nodes SET file_id=$2,updated_at=$3 WHERE id=$1`, node.ID, node.FileID, node.UpdatedAt)
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO storage.file_versions(file_id,registry_file_id,version_no,object_key,checksum,size_bytes,created_by,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, node.ID, record.ID, node.Version, record.ObjectKey, record.Checksum, record.Size, record.OwnerID, node.UpdatedAt)
	if err != nil {
		return err
	}
	return tx.Commit()
}
