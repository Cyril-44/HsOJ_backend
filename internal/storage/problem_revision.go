package storage

import (
	"context"
	"database/sql"
	"github.com/google/uuid"
)

type ProblemFileRevisionHook func(context.Context, *sql.Tx, uuid.UUID, string, uuid.UUID, uuid.UUID, string, string, int) (int, bool, error)
type ProblemWriteReceipt struct {
	ExpectedRevision int
	Version          int
}
type problemReceiptKey struct{}

func WithProblemWrite(ctx context.Context, receipt *ProblemWriteReceipt) context.Context {
	return context.WithValue(ctx, problemReceiptKey{}, receipt)
}
func problemReceipt(ctx context.Context) *ProblemWriteReceipt {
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
		rows, err := s.db.QueryContext(ctx, `SELECT f.id::text,f.category,COALESCE(f.owner_id,'00000000-0000-0000-0000-000000000000'),f.problem_slug,e.path,f.object_key,f.content_type,COALESCE(f.checksum_sha256,''),f.size_bytes,false,f.created_at FROM storage.problem_file_entries e JOIN storage.problem_file_revisions r ON r.id=e.revision_id JOIN storage.files f ON f.id=e.file_id WHERE r.id=$1 AND EXISTS(SELECT 1 FROM problem.revisions pr JOIN problem.problems p ON p.id=pr.problem_id WHERE p.slug=$2 AND pr.file_manifest_id=r.id) ORDER BY e.path`, manifest, slug)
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

// The callback is used only by isolated in-memory fixtures; SQL reads the head directly.
func (s *Service) SetProblemFileHeadReader(read func(string) uuid.UUID) { s.problemFileHead = read }
