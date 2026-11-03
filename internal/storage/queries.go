package storage

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

const fileColumns = `id::text, category, COALESCE(owner_id,'00000000-0000-0000-0000-000000000000'), problem_slug, path, object_key, content_type, COALESCE(checksum_sha256,''), size_bytes, deleted_at IS NOT NULL, created_at`

type rowScanner interface{ Scan(...any) error }

func scanFile(row rowScanner) (FileRecord, error) {
	var f FileRecord
	err := row.Scan(&f.ID, &f.Category, &f.OwnerID, &f.ProblemSlug, &f.Path, &f.ObjectKey, &f.ContentType, &f.Checksum, &f.Size, &f.Deleted, &f.CreatedAt)
	f.Name = f.Path
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return f, err
}

func (s *Service) fileRow(ctx context.Context, id string) (FileRecord, error) {
	if _, err := uuid.Parse(id); err != nil {
		return FileRecord{}, ErrInvalid
	}
	return scanFile(s.db.QueryRowContext(ctx, `SELECT `+fileColumns+` FROM storage.files WHERE id=$1`, id))
}

func (s *Service) sqlDrive(ctx context.Context, owner uuid.UUID, name string) (Drive, error) {
	var d Drive
	err := s.db.QueryRowContext(ctx, `INSERT INTO storage.drives(id,name,bucket,owner_id,tree_format_version) VALUES($1,$2,$3,$4,1)
	 ON CONFLICT(owner_id) DO UPDATE SET owner_id=EXCLUDED.owner_id RETURNING id::text,owner_id::text,name,created_at,revision_no`, uuid.NewString(), name+"'s drive", s.bucket, owner).Scan(&d.ID, &d.OwnerID, &d.Name, &d.CreatedAt, &d.RevisionNo)
	return d, err
}

func qualifiedFileColumns(alias string) string {
	return alias + `.id::text,` + alias + `.category,COALESCE(` + alias + `.owner_id,'00000000-0000-0000-0000-000000000000'),` + alias + `.problem_slug,` + alias + `.path,` + alias + `.object_key,` + alias + `.content_type,COALESCE(` + alias + `.checksum_sha256,''),` + alias + `.size_bytes,` + alias + `.deleted_at IS NOT NULL,` + alias + `.created_at`
}
