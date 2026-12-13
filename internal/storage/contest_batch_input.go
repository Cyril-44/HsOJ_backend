package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"hsoj/internal/platform/config"
)

var defaultBatchInputBytes = config.DefaultContestBatchConfig().MultipartLimitBytes()

// StoreContestBatchInput writes private request bytes as an immutable object
// and registers them only after the complete stream has been validated.
func (s *Service) StoreContestBatchInput(ctx context.Context, actor uuid.UUID, contentType string, body io.Reader, size int64) (uuid.UUID, error) {
	maxBytes := s.maxBatchInputBytes()
	if actor == uuid.Nil || body == nil || size < -1 || size > maxBytes || ctx.Err() != nil {
		return uuid.Nil, ErrInvalid
	}
	contentType, err := safeBatchContentType(contentType)
	if err != nil {
		return uuid.Nil, err
	}
	id := uuid.New()
	key := id.String()
	hash := sha256.New()
	limited := &batchInputReader{ctx: ctx, source: body, hash: hash, maxBytes: maxBytes}
	var memory []byte
	if s.client == nil {
		if s.db != nil {
			return uuid.Nil, errors.New("contest batch input requires MinIO when database storage is enabled")
		}
		memory, err = io.ReadAll(limited)
	} else {
		objectSize := size
		if objectSize < 0 {
			objectSize = -1
		}
		_, err = s.client.PutObject(ctx, s.bucket, key, limited, objectSize, minio.PutObjectOptions{ContentType: contentType})
		if err == nil {
			_, err = io.Copy(io.Discard, limited)
		}
	}
	if err != nil {
		if errors.Is(err, ErrInvalid) || errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return uuid.Nil, ErrInvalid
		}
		return uuid.Nil, err
	}
	if size >= 0 && limited.count != size || limited.count > maxBytes {
		return uuid.Nil, ErrInvalid
	}
	if ctx.Err() != nil {
		return uuid.Nil, ErrInvalid
	}
	record := FileRecord{ID: key, ObjectKey: key, Category: ContestBatchInput, OwnerID: actor,
		ContentType: contentType, Checksum: hex.EncodeToString(hash.Sum(nil)), Size: limited.count, CreatedAt: time.Now().UTC(), content: string(memory)}
	if s.db != nil {
		_, err = s.db.ExecContext(ctx, `INSERT INTO storage.files(id,category,owner_id,path,object_key,content_type,size_bytes,checksum_sha256,created_by,created_at,updated_at) VALUES($1::uuid,'contest_batch_input',$2::uuid,'',$1::uuid::text,$3,$4,$5,$2::uuid,$6,$6)`, id, actor, contentType, limited.count, record.Checksum, record.CreatedAt)
		if err != nil {
			return uuid.Nil, err
		}
	} else {
		s.mu.Lock()
		s.files[key] = &record
		s.mu.Unlock()
	}
	return id, nil
}

// OpenContestBatchInput resolves a staged input only for its registering actor.
func (s *Service) OpenContestBatchInput(ctx context.Context, actor, id uuid.UUID) (io.ReadCloser, error) {
	if actor == uuid.Nil || id == uuid.Nil {
		return nil, ErrNotFound
	}
	var record FileRecord
	var err error
	if s.db != nil {
		record, err = scanFile(s.db.QueryRowContext(ctx, `SELECT `+fileColumns+` FROM storage.files WHERE id=$1 AND category='contest_batch_input' AND owner_id=$2 AND deleted_at IS NULL`, id, actor))
	} else {
		s.mu.RLock()
		f := s.files[id.String()]
		if f != nil && f.Category == ContestBatchInput && f.OwnerID == actor && !f.Deleted {
			record = *f
		} else {
			err = ErrNotFound
		}
		s.mu.RUnlock()
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if record.Category != ContestBatchInput || record.OwnerID != actor || record.ObjectKey != id.String() || record.Size > s.maxBatchInputBytes() {
		return nil, ErrNotFound
	}
	return s.OpenRecord(ctx, record, -1, -1)
}

func safeBatchContentType(value string) (string, error) {
	if value == "" {
		return "application/octet-stream", nil
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return "", ErrInvalid
	}
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil || mediaType == "" {
		return "", ErrInvalid
	}
	return mime.FormatMediaType(mediaType, params), nil
}

type batchInputReader struct {
	ctx      context.Context
	source   io.Reader
	hash     io.Writer
	count    int64
	maxBytes int64
}

func (r *batchInputReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	maxBytes := r.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultBatchInputBytes
	}
	remaining := maxBytes + 1 - r.count
	if remaining <= 0 {
		return 0, ErrInvalid
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := r.source.Read(p)
	if n > 0 {
		r.count += int64(n)
		_, _ = r.hash.Write(p[:n])
		if r.count > maxBytes {
			return n, ErrInvalid
		}
	}
	if err == nil && n == 0 {
		return 0, fmt.Errorf("%w: input stream made no progress", ErrInvalid)
	}
	return n, err
}
