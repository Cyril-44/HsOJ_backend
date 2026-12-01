package storage

import (
	"context"
	"database/sql"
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
	return s.cloneRecord(ctx, source, owner, category, slug, name)
}

// CloneOwnedUserdata validates a pinned private source and copies it after one
// registry lookup. The parent snapshot must already have been authorized.
func (s *Service) CloneOwnedUserdata(ctx context.Context, id string, sourceOwner, owner uuid.UUID, name string) (FileRecord, error) {
	source, err := s.PinnedRecord(ctx, id)
	if err != nil {
		return FileRecord{}, err
	}
	if source.Category != UserData || source.OwnerID != sourceOwner {
		return FileRecord{}, ErrForbidden
	}
	return s.cloneRecord(ctx, source, owner, UserData, "", name)
}

func (s *Service) cloneRecord(ctx context.Context, source FileRecord, owner uuid.UUID, category Category, slug, name string) (FileRecord, error) {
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
		_, err := s.client.CopyObject(ctx, minio.CopyDestOptions{Bucket: s.bucket, Object: record.ObjectKey}, minio.CopySrcOptions{Bucket: s.bucket, Object: source.ObjectKey})
		if err != nil {
			return FileRecord{}, err
		}
	}
	var err error
	if s.db != nil {
		err = insertFile(ctx, s.db, record)
	} else {
		s.mu.Lock()
		s.files[record.ID] = &record
		s.mu.Unlock()
	}
	return record, err
}

// CommitProblemFork binds private staging objects and the initial manifest in
// the creator's transaction. A conflicting slug rolls back every binding.
func (s *Service) CommitProblemFork(ctx context.Context, tx *sql.Tx, actor, problemID uuid.UUID, staging, slug, reason string, staged []FileRecord) (uuid.UUID, error) {
	if actor == uuid.Nil || problemID == uuid.Nil {
		return uuid.Nil, ErrInvalid
	}
	files := []FileRecord{}
	for _, file := range staged {
		if file.OwnerID != actor || file.ProblemSlug != staging || (file.Category != ProblemFile && file.Category != TestData) {
			return uuid.Nil, ErrInvalid
		}
		if file.Category == ProblemFile {
			file.ProblemSlug = slug
			files = append(files, file)
		}
	}
	id, operation := uuid.New(), uuid.New()
	now := time.Now().UTC()
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, file := range staged {
			record := s.files[file.ID]
			if record == nil || record.ProblemSlug != staging || record.OwnerID != actor {
				return uuid.Nil, ErrInvalid
			}
		}
		for _, file := range staged {
			s.files[file.ID].ProblemSlug = slug
		}
		if len(files) == 0 {
			return uuid.Nil, nil
		}
		s.problemHistory[slug] = []problemFileSnapshot{{ManifestID: id, Entry: fileOperation{Revision: 1, ID: operation, Action: "baseline", ActorID: actor, Reason: reason, CreatedAt: now}, Files: files}}
		return id, nil
	}
	if tx == nil {
		return uuid.Nil, ErrInvalid
	}
	for _, file := range staged {
		result, err := tx.ExecContext(ctx, `UPDATE storage.files SET problem_slug=$2,updated_at=now() WHERE id=$1 AND problem_slug=$3 AND owner_id=$4 AND deleted_at IS NULL`, file.ID, slug, staging, actor)
		if err != nil {
			return uuid.Nil, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return uuid.Nil, err
		}
		if count != 1 {
			return uuid.Nil, ErrInvalid
		}
	}
	if len(files) == 0 {
		return uuid.Nil, nil
	}
	changes, _ := json.Marshal(ProblemFileChanges(nil, files))
	_, err := tx.ExecContext(ctx, `INSERT INTO storage.problem_file_revisions(id,problem_id,problem_slug,revision_no,operation_id,action,actor_id,reason,file_count,changes,created_at)VALUES($1,$2,$3,1,$4,'baseline',$5,$6,$7,$8,$9)`, id, problemID, slug, operation, actor, reason, len(files), changes, now)
	if err != nil {
		return uuid.Nil, err
	}
	for _, file := range files {
		if _, err = tx.ExecContext(ctx, `INSERT INTO storage.problem_file_entries(revision_id,file_id,path)VALUES($1,$2,$3)`, id, file.ID, file.Path); err != nil {
			return uuid.Nil, err
		}
	}
	return id, nil
}
