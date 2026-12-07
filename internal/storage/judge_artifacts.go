package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
)

// JudgeArtifactScope is the identity authenticated by worker object metadata.
type JudgeArtifactScope struct {
	JobID, RunID, CaseID, Kind, SHA256 string
	Attempt                            int
}

func (s JudgeArtifactScope) valid() bool {
	_, hashErr := hex.DecodeString(s.SHA256)
	kindOK := false
	switch s.Kind {
	case "output", "feed", "stageAOutput", "stderr", "checkerOutput", "compileOutput":
		kindOK = true
	}
	caseShape := s.CaseID != "" || s.Kind == "compileOutput"
	return uuid.Validate(s.JobID) == nil && uuid.Validate(s.RunID) == nil && caseShape && kindOK && s.Attempt > 0 && len(s.SHA256) == 64 && hashErr == nil
}

// PrepareJudgeArtifact validates a worker-uploaded object without downloading
// it. The worker uses the same MinIO identity and writes directly to the
// dedicated private bucket; this method only stats and validates metadata.
func (s *Service) PrepareJudgeArtifact(ctx context.Context, id, owner uuid.UUID, slug string, size int64, scope JudgeArtifactScope) (FileRecord, error) {
	if id == uuid.Nil || owner == uuid.Nil || size < 0 || !scope.valid() {
		return FileRecord{}, ErrInvalid
	}
	record := FileRecord{ID: id.String(), ObjectKey: id.String(), Category: JudgeArtifact, OwnerID: owner, ProblemSlug: slug, ContentType: "application/octet-stream", Checksum: strings.ToLower(scope.SHA256), Size: size, CreatedAt: time.Now().UTC()}
	if s.artifactClient == nil {
		return record, nil // Explicit memory-only fixture mode.
	}
	info, err := s.artifactClient.StatObject(ctx, s.artifactBucket, record.ObjectKey, minio.StatObjectOptions{})
	if err != nil {
		response := minio.ToErrorResponse(err)
		if response.Code == "NoSuchKey" || response.Code == "NoSuchObject" {
			return FileRecord{}, ErrNotFound
		}
		return FileRecord{}, fmt.Errorf("stat staged judge artifact: %w", err)
	}
	if info.Size != size {
		return FileRecord{}, fmt.Errorf("%w: judge artifact size mismatch", ErrInvalid)
	}
	metadata := info.UserMetadata
	expectedMetadata := map[string]string{"hsoj-job-id": scope.JobID, "hsoj-run-id": scope.RunID, "hsoj-attempt": fmt.Sprint(scope.Attempt), "hsoj-kind": scope.Kind, "hsoj-sha256": strings.ToLower(scope.SHA256)}
	if scope.CaseID != "" {
		expectedMetadata["hsoj-case-id"] = scope.CaseID
	}
	for key, expected := range expectedMetadata {
		actual := ""
		for mk, mv := range metadata {
			if strings.EqualFold(mk, key) {
				actual = mv
				break
			}
		}
		if actual != expected {
			return FileRecord{}, fmt.Errorf("%w: judge artifact metadata mismatch: %s", ErrInvalid, key)
		}
	}
	return record, nil
}

// ReadJudgeArtifact returns at most maxBytes after revalidating persisted file
// ownership and worker metadata. It never trusts a client-provided category.
func (s *Service) ReadJudgeArtifact(ctx context.Context, id, owner uuid.UUID, slug string, scope JudgeArtifactScope, maxBytes int64) ([]byte, error) {
	if id == uuid.Nil || owner == uuid.Nil || maxBytes < 0 || !scope.valid() {
		return nil, ErrInvalid
	}
	var record FileRecord
	var err error
	if s.db != nil {
		record, err = s.fileRow(ctx, id.String())
	} else {
		s.mu.RLock()
		saved := s.files[id.String()]
		if saved != nil {
			record = *saved
		}
		s.mu.RUnlock()
		if saved == nil {
			err = ErrNotFound
		}
	}
	if err != nil {
		return nil, err
	}
	if record.Category != JudgeArtifact || record.OwnerID != owner || record.ProblemSlug != slug || record.Checksum != strings.ToLower(scope.SHA256) {
		return nil, ErrForbidden
	}
	if s.artifactClient == nil && s.db == nil {
		s.mu.RLock()
		fixtureScope, ok := s.judgeArtifactScopes[id.String()]
		s.mu.RUnlock()
		if !ok || fixtureScope != scope {
			return nil, ErrNotFound
		}
	}
	if _, err := s.PrepareJudgeArtifact(ctx, id, owner, slug, record.Size, scope); err != nil {
		return nil, err
	}
	expectedBytes := record.Size
	if expectedBytes > maxBytes {
		expectedBytes = maxBytes
	}
	if s.artifactClient == nil {
		if int64(len(record.content)) != record.Size {
			return nil, ErrNotFound
		}
		return []byte(record.content[:expectedBytes]), nil
	}
	if expectedBytes == 0 && record.Size > 0 {
		return []byte{}, nil
	}
	object, err := s.artifactClient.GetObject(ctx, s.artifactBucket, record.ObjectKey, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer object.Close()
	limit := expectedBytes
	if record.Size <= maxBytes {
		limit++
	}
	data, err := io.ReadAll(io.LimitReader(object, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != expectedBytes || (record.Size <= maxBytes && int64(len(data)) != record.Size) {
		return nil, fmt.Errorf("%w: judge artifact read size mismatch", ErrInvalid)
	}
	if record.Size <= maxBytes {
		sum := sha256.Sum256(data)
		if fmt.Sprintf("%x", sum) != strings.ToLower(record.Checksum) {
			return nil, fmt.Errorf("%w: judge artifact checksum mismatch", ErrInvalid)
		}
	}
	return data, nil
}

// SeedJudgeArtifactFixture installs a staged artifact in explicit memory-only
// test services. It is unavailable when a database or MinIO client is attached.
func (s *Service) SeedJudgeArtifactFixture(id, owner uuid.UUID, slug string, scope JudgeArtifactScope, content []byte) error {
	if s.artifactClient != nil || s.db != nil || id == uuid.Nil || owner == uuid.Nil || !scope.valid() {
		return ErrInvalid
	}
	if fmt.Sprintf("%x", sha256.Sum256(content)) != strings.ToLower(scope.SHA256) {
		return ErrInvalid
	}
	record := FileRecord{ID: id.String(), ObjectKey: id.String(), Category: JudgeArtifact, OwnerID: owner, ProblemSlug: slug, Checksum: strings.ToLower(scope.SHA256), Size: int64(len(content)), ContentType: "application/octet-stream", CreatedAt: time.Now().UTC(), content: string(content)}
	if err := s.RegisterJudgeArtifacts(context.Background(), nil, []FileRecord{record}); err != nil {
		return err
	}
	s.mu.Lock()
	s.files[id.String()].content = string(content)
	s.judgeArtifactScopes[id.String()] = scope
	s.mu.Unlock()
	return nil
}

// RegisterJudgeArtifacts inserts the file registry rows in the caller's
// result transaction. Existing matching UUIDs are accepted idempotently;
// mismatched or differently categorized rows are rejected.
func (s *Service) RegisterJudgeArtifacts(ctx context.Context, tx *sql.Tx, records []FileRecord) error {
	for _, record := range records {
		if record.CreatedAt.IsZero() {
			record.CreatedAt = time.Now().UTC()
		}
		id, err := uuid.Parse(record.ID)
		if err != nil || id == uuid.Nil || record.Category != JudgeArtifact || record.ObjectKey != record.ID || record.OwnerID == uuid.Nil || record.Size < 0 || len(record.Checksum) != 64 {
			return ErrInvalid
		}
		if tx == nil {
			if s.db != nil {
				return ErrInvalid
			}
			s.mu.Lock()
			if previous := s.files[record.ID]; previous != nil && (previous.Category != JudgeArtifact || previous.OwnerID != record.OwnerID || previous.ProblemSlug != record.ProblemSlug || previous.Size != record.Size || previous.Checksum != record.Checksum) {
				s.mu.Unlock()
				return ErrInvalid
			}
			copy := record
			s.files[record.ID] = &copy
			s.mu.Unlock()
			continue
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO storage.files(id,category,owner_id,problem_slug,path,object_key,content_type,size_bytes,checksum_sha256,created_by,created_at,updated_at)
		VALUES($1::uuid,'judge_artifact',$2::uuid,$3,'',$1::uuid::text,'application/octet-stream',$4,$5,$2::uuid,$6,$6) ON CONFLICT(id) DO NOTHING`, id, record.OwnerID, record.ProblemSlug, record.Size, record.Checksum, record.CreatedAt)
		if err != nil {
			return err
		}
		var category, slug, key, checksum string
		var owner uuid.UUID
		var size int64
		err = tx.QueryRowContext(ctx, `SELECT category,COALESCE(owner_id,'00000000-0000-0000-0000-000000000000'),problem_slug,object_key,size_bytes,COALESCE(checksum_sha256,'') FROM storage.files WHERE id=$1`, id).Scan(&category, &owner, &slug, &key, &size, &checksum)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if category != string(JudgeArtifact) || owner != record.OwnerID || slug != record.ProblemSlug || key != record.ID || size != record.Size || !strings.EqualFold(checksum, record.Checksum) {
			return ErrInvalid
		}
	}
	return nil
}
