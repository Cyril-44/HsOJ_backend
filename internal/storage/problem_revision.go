package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"sort"
)

type ProblemFileRevisionHook func(context.Context, *sql.Tx, uuid.UUID, string, uuid.UUID, uuid.UUID, string, string, int) (int, bool, error)
type ProblemWriteReceipt struct {
	ExpectedRevision int
	AllowRebase      bool
	BaseVersion      int
	Version          int
}
type problemReceiptKey struct{}

func WithProblemWrite(ctx context.Context, receipt *ProblemWriteReceipt) context.Context {
	return context.WithValue(ctx, problemReceiptKey{}, receipt)
}
func problemReceipt(ctx context.Context) *ProblemWriteReceipt {
	return ProblemWriteReceiptFromContext(ctx)
}

// ProblemWriteReceiptFromContext exposes the write receipt to API response
// middleware after the storage commit fills its revision fields.
func ProblemWriteReceiptFromContext(ctx context.Context) *ProblemWriteReceipt {
	v, _ := ctx.Value(problemReceiptKey{}).(*ProblemWriteReceipt)
	return v
}
func (s *Service) SetProblemFileRevisionHook(hook ProblemFileRevisionHook) {
	s.problemRevisionHook = hook
}

func (s *Service) ProblemFilesAt(ctx context.Context, slug string, manifest uuid.UUID) ([]FileRecord, error) {
	if manifest == uuid.Nil {
		return []FileRecord{}, nil
	}
	if s.db != nil {
		var problemID uuid.UUID
		if err := s.db.QueryRowContext(ctx, `SELECT id FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL`, slug).Scan(&problemID); err != nil {
			return nil, err
		}
		return s.ProblemFilesAtProblem(ctx, problemID, slug, manifest)
	}
	return s.ProblemFilesAtProblem(ctx, uuid.Nil, slug, manifest)
}

// ProblemFilesAtProblem reads one immutable manifest only when it belongs to
// problemID. slug is used only by in-memory fixtures.
func (s *Service) ProblemFilesAtProblem(ctx context.Context, problemID uuid.UUID, slug string, manifest uuid.UUID) ([]FileRecord, error) {
	if manifest == uuid.Nil || slug == "" || s.db != nil && problemID == uuid.Nil {
		return nil, ErrInvalid
	}
	if s.db != nil {
		rows, err := s.db.QueryContext(ctx, `SELECT f.id::text,f.category,COALESCE(f.owner_id,'00000000-0000-0000-0000-000000000000'),f.problem_slug,e.path,f.object_key,f.content_type,COALESCE(f.checksum_sha256,''),f.size_bytes,false,f.created_at FROM storage.problem_file_entries e JOIN storage.problem_file_revisions r ON r.id=e.revision_id JOIN storage.files f ON f.id=e.file_id WHERE r.id=$1 AND r.problem_id=$2 AND EXISTS(SELECT 1 FROM problem.revisions pr WHERE pr.problem_id=$2 AND pr.file_manifest_id=r.id) ORDER BY e.path`, manifest, problemID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []FileRecord{}
		for rows.Next() {
			f, err := scanFile(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, f)
		}
		return out, rows.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	history := s.problemHistory[slug]
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].ManifestID == manifest {
			return append([]FileRecord{}, history[i].Files...), nil
		}
	}
	return nil, ErrNotFound
}

func ProblemFileChanges(before, after []FileRecord) []ProblemFileChange {
	old, next := map[string]FileRecord{}, map[string]FileRecord{}
	for _, f := range before {
		old[f.Path] = f
	}
	for _, f := range after {
		next[f.Path] = f
	}
	return fileChanges(old, next)
}

// ProblemFileOperationChanges returns the immutable per-commit changes for a
// grouped upload operation, through the requested manifest only. Later chunks
// with the same operation ID are excluded from earlier history revisions.
func (s *Service) ProblemFileOperationChanges(ctx context.Context, slug string, operationID, manifestID uuid.UUID) ([]ProblemFileChange, error) {
	if s.db != nil {
		var problemID uuid.UUID
		if err := s.db.QueryRowContext(ctx, `SELECT id FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL`, slug).Scan(&problemID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrNotFound
			}
			return nil, err
		}
		return s.ProblemFileOperationChangesForProblem(ctx, problemID, slug, operationID, manifestID)
	}
	return s.ProblemFileOperationChangesForProblem(ctx, uuid.Nil, slug, operationID, manifestID)
}

// ProblemFileOperationChangesForProblem returns grouped changes scoped to a
// stable problem identity. slug is used only by in-memory fixtures.
func (s *Service) ProblemFileOperationChangesForProblem(ctx context.Context, problemID uuid.UUID, slug string, operationID, manifestID uuid.UUID) ([]ProblemFileChange, error) {
	if slug == "" || operationID == uuid.Nil || manifestID == uuid.Nil || s.db != nil && problemID == uuid.Nil {
		return nil, ErrInvalid
	}
	if s.db != nil {
		rows, err := s.db.QueryContext(ctx, `SELECT changes FROM storage.problem_file_revisions
			WHERE problem_id=$1 AND operation_id=$2 AND revision_no <= (
				SELECT revision_no FROM storage.problem_file_revisions
				WHERE id=$3 AND problem_id=$1 AND operation_id=$2
			) ORDER BY revision_no`, problemID, operationID, manifestID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		changes := []ProblemFileChange{}
		found := false
		for rows.Next() {
			found = true
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return nil, err
			}
			var chunk []ProblemFileChange
			if err := json.Unmarshal(raw, &chunk); err != nil {
				return nil, err
			}
			changes = append(changes, chunk...)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if !found {
			return nil, ErrNotFound
		}
		return changes, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	history := s.problemHistory[slug]
	var through int64 = -1
	for _, snapshot := range history {
		if snapshot.ManifestID == manifestID && snapshot.Entry.ID == operationID {
			through = snapshot.Entry.Revision
			break
		}
	}
	if through < 0 {
		return nil, ErrNotFound
	}
	type chunk struct {
		revision int64
		changes  []ProblemFileChange
	}
	chunks := make([]chunk, 0)
	for _, snapshot := range history {
		if snapshot.Entry.ID == operationID && snapshot.Entry.Revision <= through {
			chunks = append(chunks, chunk{revision: snapshot.Entry.Revision, changes: snapshot.Changes})
		}
	}
	sort.Slice(chunks, func(i, j int) bool { return chunks[i].revision < chunks[j].revision })
	changes := []ProblemFileChange{}
	for _, part := range chunks {
		changes = append(changes, part.changes...)
	}
	return changes, nil
}

// The callback is used only by isolated in-memory fixtures; SQL reads the head directly.
func (s *Service) SetProblemFileHeadReader(read func(string) uuid.UUID) { s.problemFileHead = read }
