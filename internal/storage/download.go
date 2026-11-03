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
