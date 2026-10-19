package storage

import (
	"context"

	"github.com/google/uuid"
)

func (s *Service) Record(fileID string) (FileRecord, error) {
	if s.db != nil {
		f, err := s.fileRow(context.Background(), fileID)
		if err == nil && f.Deleted {
			return FileRecord{}, ErrNotFound
		}
		return f, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	f := s.files[fileID]
	if f == nil || f.Deleted {
		return FileRecord{}, ErrNotFound
	}
	return *f, nil
}

// AuthorizeDownload checks stored metadata, never a caller-supplied category.
// Testdata bytes are never served through the generic download route; they go
// through problem-scoped preview endpoints that enforce problem visibility.
func (s *Service) AuthorizeDownload(actor uuid.UUID, fileID string) (FileRecord, error) {
	if actor == uuid.Nil {
		return FileRecord{}, ErrForbidden
	}
	f, err := s.Record(fileID)
	if err != nil {
		return FileRecord{}, err
	}
	switch f.Category {
	case Assets:
	case UserData:
		if f.OwnerID != actor {
			return FileRecord{}, ErrForbidden
		}
	default:
		return FileRecord{}, ErrForbidden
	}
	return f, nil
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
		_, err = tx.ExecContext(ctx, `UPDATE storage.drive_nodes SET file_id=$2,updated_at=$3,deleted_at=NULL WHERE id=$1`, node.ID, node.FileID, node.UpdatedAt)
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
