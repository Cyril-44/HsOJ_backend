package storage

import (
	"context"
	"database/sql"

	"github.com/google/uuid"
)

func (s *Service) ValidateStatementAttachment(ctx context.Context, actor uuid.UUID, slug string, id uuid.UUID, allowOwned bool) error {
	record, err := s.Record(id.String())
	if err != nil || record.Category != Assets {
		return ErrInvalid
	}
	if allowOwned && record.OwnerID == actor {
		return nil
	}
	if s.IsStatementAttachment(ctx, slug, id.String()) {
		return nil
	}
	return ErrForbidden
}

func (s *Service) BindInitialStatementAttachments(ctx context.Context, tx *sql.Tx, actor, problemID uuid.UUID, slug string, ids []uuid.UUID) error {
	if actor == uuid.Nil || problemID == uuid.Nil || slug == "" {
		return ErrInvalid
	}
	for _, id := range ids {
		if id == uuid.Nil {
			return ErrInvalid
		}
		if tx != nil {
			result, err := tx.ExecContext(ctx, `INSERT INTO storage.problem_statement_attachments(problem_id,file_id,created_by) SELECT p.id,f.id,$3 FROM problem.problems p JOIN storage.files f ON f.id=$2 WHERE p.id=$1 AND f.category='assets' AND f.owner_id=$3 AND f.deleted_at IS NULL ON CONFLICT(problem_id,file_id) DO NOTHING`, problemID, id, actor)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err == nil && n == 0 {
				var exists bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage.problem_statement_attachments WHERE problem_id=$1 AND file_id=$2)`, problemID, id).Scan(&exists); err != nil {
					return err
				}
				if !exists {
					return ErrForbidden
				}
			}
			continue
		}
		record, err := s.Record(id.String())
		if err != nil || record.Category != Assets || record.OwnerID != actor {
			return ErrForbidden
		}
		if err := s.BindStatementAttachment(ctx, actor, slug, id.String()); err != nil {
			return err
		}
	}
	return nil
}

// BindForkStatementAttachments binds immutable statement assets referenced by a
// forked snapshot to the newly created problem, allowing references already bound
// to the source problem even when originally uploaded by another collaborator.
func (s *Service) BindForkStatementAttachments(ctx context.Context, tx *sql.Tx, actor, problemID uuid.UUID, slug, sourceSlug string, ids []uuid.UUID) error {
	if actor == uuid.Nil || problemID == uuid.Nil || slug == "" || sourceSlug == "" {
		return ErrInvalid
	}
	for _, id := range ids {
		if id == uuid.Nil {
			return ErrInvalid
		}
		if tx != nil {
			result, err := tx.ExecContext(ctx, `INSERT INTO storage.problem_statement_attachments(problem_id,file_id,created_by) SELECT p.id,f.id,$3 FROM problem.problems p JOIN storage.files f ON f.id=$2 WHERE p.id=$1 AND f.category='assets' AND f.deleted_at IS NULL AND (f.owner_id=$3 OR EXISTS (SELECT 1 FROM storage.problem_statement_attachments sa JOIN problem.problems sp ON sp.id=sa.problem_id WHERE sp.slug=$4 AND sp.deleted_at IS NULL AND sa.file_id=f.id)) ON CONFLICT(problem_id,file_id) DO NOTHING`, problemID, id, actor, sourceSlug)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err == nil && n == 0 {
				var exists bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage.problem_statement_attachments WHERE problem_id=$1 AND file_id=$2)`, problemID, id).Scan(&exists); err != nil {
					return err
				}
				if !exists {
					return ErrForbidden
				}
			}
			continue
		}
		record, err := s.Record(id.String())
		if err != nil || record.Category != Assets || (record.OwnerID != actor && !s.IsStatementAttachment(ctx, sourceSlug, id.String())) {
			return ErrForbidden
		}
		if err := s.BindStatementAttachment(ctx, actor, slug, id.String()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) PutStatementAttachment(ctx context.Context, actor uuid.UUID, slug, name, content, contentType string) (*FileRecord, error) {
	if actor == uuid.Nil || slug == "" {
		return nil, ErrInvalid
	}
	record, err := s.prepareObject(ctx, Assets, actor, "", name, content, contentType)
	if err != nil {
		return nil, err
	}
	if s.db != nil {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if err = insertFile(ctx, tx, *record); err != nil {
			return nil, err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO storage.problem_statement_attachments(problem_id,file_id,created_by) SELECT p.id,$2,$3 FROM problem.problems p WHERE p.slug=$1 AND p.deleted_at IS NULL`, slug, record.ID, actor)
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err == nil && n == 0 {
			return nil, ErrNotFound
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return record, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statementAttachments[slug] == nil {
		s.statementAttachments[slug] = map[string]bool{}
	}
	s.files[record.ID] = record
	s.statementAttachments[slug][record.ID] = true
	return record, nil
}

// BindStatementAttachment makes an assets object available to a single
// problem's statement. The object itself remains immutable and may be shared
// by more than one problem through independent bindings.
func (s *Service) BindStatementAttachment(ctx context.Context, actor uuid.UUID, slug, fileID string) error {
	id, err := uuid.Parse(fileID)
	if err != nil || id == uuid.Nil || actor == uuid.Nil || slug == "" {
		return ErrInvalid
	}
	record, err := s.Record(id.String())
	if err != nil || record.Category != Assets {
		return ErrInvalid
	}
	if s.db != nil {
		result, err := s.db.ExecContext(ctx, `INSERT INTO storage.problem_statement_attachments(problem_id,file_id,created_by) SELECT p.id,$2,$3 FROM problem.problems p WHERE p.slug=$1 AND p.deleted_at IS NULL ON CONFLICT(problem_id,file_id) DO NOTHING`, slug, id, actor)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err == nil && n == 0 {
			var exists bool
			if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL)`, slug).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return ErrNotFound
			}
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files[id.String()] == nil {
		return ErrNotFound
	}
	if s.statementAttachments[slug] == nil {
		s.statementAttachments[slug] = map[string]bool{}
	}
	s.statementAttachments[slug][id.String()] = true
	return nil
}

func (s *Service) IsStatementAttachment(ctx context.Context, slug, fileID string) bool {
	id, err := uuid.Parse(fileID)
	if err != nil || id == uuid.Nil || slug == "" {
		return false
	}
	if s.db != nil {
		var allowed bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage.problem_statement_attachments a JOIN problem.problems p ON p.id=a.problem_id JOIN storage.files f ON f.id=a.file_id WHERE p.slug=$1 AND p.deleted_at IS NULL AND a.file_id=$2 AND f.category='assets' AND f.deleted_at IS NULL)`, slug, id).Scan(&allowed)
		return err == nil && allowed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	f := s.files[id.String()]
	return f != nil && !f.Deleted && f.Category == Assets && s.statementAttachments[slug][id.String()]
}

func (s *Service) IsProblemBoundStatementAttachment(ctx context.Context, fileID string) bool {
	id, err := uuid.Parse(fileID)
	if err != nil || id == uuid.Nil {
		return false
	}
	if s.db != nil {
		var bound bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage.problem_statement_attachments a JOIN storage.files f ON f.id=a.file_id WHERE a.file_id=$1 AND f.category='assets' AND f.deleted_at IS NULL)`, id).Scan(&bound)
		return err == nil && bound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ids := range s.statementAttachments {
		if ids[id.String()] {
			return true
		}
	}
	return false
}

func (s *Service) StatementAttachment(ctx context.Context, slug, fileID string) (FileRecord, error) {
	if !s.IsStatementAttachment(ctx, slug, fileID) {
		return FileRecord{}, ErrNotFound
	}
	return s.Record(fileID)
}

// StatementAttachmentFileIDs returns all scoped bindings for editor listing.
func (s *Service) StatementAttachmentFileIDs(ctx context.Context, slug string) ([]string, error) {
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		out := []string{}
		for id := range s.statementAttachments[slug] {
			if f := s.files[id]; f != nil && !f.Deleted && f.Category == Assets {
				out = append(out, id)
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT a.file_id::text FROM storage.problem_statement_attachments a JOIN problem.problems p ON p.id=a.problem_id JOIN storage.files f ON f.id=a.file_id WHERE p.slug=$1 AND p.deleted_at IS NULL AND f.category='assets' AND f.deleted_at IS NULL ORDER BY f.created_at,a.file_id`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
