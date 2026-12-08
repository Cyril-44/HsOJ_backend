package storage

import (
	"context"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/minio/minio-go/v7"
)

const PreviewBytes = 1024

// PinnedRecord resolves an immutable UUID retained by a history revision even
// when its live listing was hidden. Callers must authorize that parent revision.
// Ordinary download/list endpoints continue to use Record and their own gates.
func (s *Service) PinnedRecord(ctx context.Context, id string) (FileRecord, error) {
	if s.db != nil {
		return s.fileRow(ctx, id)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	record := s.files[id]
	if record == nil {
		return FileRecord{}, ErrNotFound
	}
	return *record, nil
}

// Preview reads only the prefix needed for a UTF-8-safe 1 KiB preview.
// Authorization belongs to the caller; complete object reads still verify SHA256.
func (s *Service) Preview(ctx context.Context, id string) (string, int64, bool, error) {
	record, err := s.PinnedRecord(ctx, id)
	if err != nil {
		return "", 0, false, err
	}
	return s.PreviewRecord(ctx, record)
}

// GetPinned reads immutable bytes referenced by a drive/share history snapshot.
// Its caller must first authorize the snapshot or capability that pins the UUID.
func (s *Service) GetPinned(ctx context.Context, id string) (string, error) {
	record, err := s.PinnedRecord(ctx, id)
	if err != nil {
		return "", err
	}
	return s.readObject(ctx, record)
}

// PreviewRecord reads an already resolved and authorized immutable file record.
func (s *Service) PreviewRecord(ctx context.Context, record FileRecord) (string, int64, bool, error) {
	if record.Category == ContestBatchInput {
		return "", 0, false, ErrForbidden
	}
	limit := min(record.Size, int64(PreviewBytes+utf8.UTFMax))
	var data []byte
	if limit == 0 {
		return "", 0, false, nil
	}
	client := s.clientFor(record)
	if client == nil {
		data = []byte(record.content)
		if int64(len(data)) > limit {
			data = data[:limit]
		}
	} else {
		options := minio.GetObjectOptions{}
		if err := options.SetRange(0, limit-1); err != nil {
			return "", 0, false, err
		}
		object, err := client.GetObject(ctx, s.bucketFor(record), record.ObjectKey, options)
		if err != nil {
			return "", 0, false, err
		}
		defer object.Close()
		data, err = io.ReadAll(io.LimitReader(object, limit))
		if err != nil {
			return "", 0, false, err
		}
	}
	if int64(len(data)) != limit {
		return "", 0, false, fmt.Errorf("preview object size mismatch")
	}
	text := strings.ToValidUTF8(string(data), "�")
	if len(text) > PreviewBytes {
		end := PreviewBytes
		for end > 0 && !utf8.RuneStart(text[end]) {
			end--
		}
		text = text[:end]
	}
	return text, record.Size, record.Size > int64(len(text)), nil
}
