package storage

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
)

// ClonePinned creates an independent immutable object. Callers authorize the
// source snapshot before invoking it; this method is never an HTTP entrypoint.
// S3 copies stay within the bucket instead of downloading test data to the API.
func (s *Service) ClonePinned(ctx context.Context, id string, owner uuid.UUID, category Category, slug, name string) (FileRecord, error) {
	source, err := s.PinnedRecord(ctx, id)
	if err != nil {
		return FileRecord{}, err
	}
	if owner == uuid.Nil || category != UserData && category != TestData && category != ProblemFile || category != UserData && slug == "" || category == ProblemFile && !validProblemPath(name) {
		return FileRecord{}, ErrInvalid
	}
	record := source
	record.ID = uuid.NewString()
	record.ObjectKey = record.ID
	record.OwnerID = owner
	record.Category = category
	record.ProblemSlug = slug
	record.Name = name
	record.Path = ""
	record.Deleted = false
	record.CreatedAt = time.Now().UTC()
	if category == ProblemFile {
		record.Path = name
	}
	if s.client != nil {
		_, err = s.client.CopyObject(ctx, minio.CopyDestOptions{Bucket: s.bucket, Object: record.ObjectKey}, minio.CopySrcOptions{Bucket: s.bucket, Object: source.ObjectKey})
		if err != nil {
			return FileRecord{}, err
		}
	}
	if s.db != nil {
		err = insertFile(ctx, s.db, record)
	} else {
		s.mu.Lock()
		s.files[record.ID] = &record
		s.mu.Unlock()
	}
	return record, err
}

// StageForkManifest publishes no problem pointer: the creator attaches this
// complete manifest to the fork's first revision in the problem transaction.
func (s *Service) StageForkManifest(ctx context.Context, actor uuid.UUID, slug, reason string, files []FileRecord) (uuid.UUID, error) {
	if len(files) == 0 {
		return uuid.Nil, nil
	}
	id, operation := uuid.New(), uuid.New()
	now := time.Now().UTC()
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.problemHistory[slug] = []problemFileSnapshot{{ManifestID: id, Entry: fileOperation{Revision: 1, ID: operation, Action: "baseline", ActorID: actor, Reason: reason, CreatedAt: now}, Files: append([]FileRecord(nil), files...)}}
		return id, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback()
	changes, _ := json.Marshal(ProblemFileChanges(nil, files))
	_, err = tx.ExecContext(ctx, `INSERT INTO storage.problem_file_revisions(id,problem_slug,revision_no,operation_id,action,actor_id,reason,file_count,changes,created_at)VALUES($1,$2,1,$3,'baseline',$4,$5,$6,$7,$8)`, id, slug, operation, actor, reason, len(files), changes, now)
	if err != nil {
		return uuid.Nil, err
	}
	for _, file := range files {
		if file.Category != ProblemFile || file.ProblemSlug != slug || file.OwnerID != actor {
			return uuid.Nil, ErrInvalid
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO storage.problem_file_entries(revision_id,file_id,path)VALUES($1,$2,$3)`, id, file.ID, file.Path); err != nil {
			return uuid.Nil, err
		}
	}
	return id, tx.Commit()
}
