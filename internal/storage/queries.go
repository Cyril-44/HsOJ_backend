package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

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
	err := s.db.QueryRowContext(ctx, `INSERT INTO storage.drives(id,name,bucket,owner_id) VALUES($1,$2,$3,$4)
	 ON CONFLICT(owner_id) DO UPDATE SET owner_id=EXCLUDED.owner_id RETURNING id::text,owner_id::text,name,created_at`, uuid.NewString(), name+"'s drive", s.bucket, owner).Scan(&d.ID, &d.OwnerID, &d.Name, &d.CreatedAt)
	return d, err
}

func (s *Service) sqlNode(ctx context.Context, owner uuid.UUID, id string) (DriveNode, error) {
	var n DriveNode
	err := s.db.QueryRowContext(ctx, `SELECT n.id::text,n.drive_id::text,n.name,n.file_id::text,COALESCE((SELECT max(version_no) FROM storage.file_versions WHERE file_id=n.id),0),f.size_bytes,n.deleted_at,n.updated_at FROM storage.drive_nodes n JOIN storage.drives d ON d.id=n.drive_id JOIN storage.files f ON f.id=n.file_id WHERE n.id=$1 AND d.owner_id=$2`, id, owner).Scan(&n.ID, &n.DriveID, &n.Name, &n.FileID, &n.Version, &n.Size, &n.DeletedAt, &n.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return n, err
}

func (s *Service) sqlVersions(owner, id uuid.UUID) ([]Version, error) {
	if _, err := s.sqlNode(context.Background(), owner, id.String()); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT version_no,registry_file_id::text,size_bytes,COALESCE(checksum,''),created_at FROM storage.file_versions WHERE file_id=$1 ORDER BY version_no`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Version{}
	for rows.Next() {
		var v Version
		if err := rows.Scan(&v.VersionNo, &v.FileID, &v.Size, &v.Checksum, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Service) sqlNodes(owner uuid.UUID) ([]DriveNode, error) {
	d, err := s.sqlDrive(context.Background(), owner, "")
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT n.id::text,n.drive_id::text,n.name,n.file_id::text,(SELECT max(version_no) FROM storage.file_versions WHERE file_id=n.id),f.size_bytes,n.deleted_at,n.updated_at FROM storage.drive_nodes n JOIN storage.files f ON f.id=n.file_id WHERE n.drive_id=$1 ORDER BY n.updated_at,n.id`, d.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DriveNode{}
	for rows.Next() {
		var n DriveNode
		if err := rows.Scan(&n.ID, &n.DriveID, &n.Name, &n.FileID, &n.Version, &n.Size, &n.DeletedAt, &n.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Service) sqlNewVersion(ctx context.Context, owner uuid.UUID, id, contentType, content string) (DriveNode, error) {
	// Check ownership before object upload; lock the node while advancing the
	// database version so concurrent writes cannot claim the same version number.
	if _, err := s.sqlNode(ctx, owner, id); err != nil {
		return DriveNode{}, err
	}
	record, err := s.Put(ctx, UserData, owner, "", content, contentType)
	if err != nil {
		return DriveNode{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return DriveNode{}, err
	}
	defer tx.Rollback()
	var n DriveNode
	err = tx.QueryRowContext(ctx, `SELECT n.id::text,n.drive_id::text,n.name FROM storage.drive_nodes n JOIN storage.drives d ON d.id=n.drive_id WHERE n.id=$1 AND d.owner_id=$2 FOR UPDATE OF n`, id, owner).Scan(&n.ID, &n.DriveID, &n.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return n, ErrNotFound
	}
	if err != nil {
		return n, err
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(max(version_no),0)+1 FROM storage.file_versions WHERE file_id=$1`, id).Scan(&n.Version)
	if err != nil {
		return n, err
	}
	n.FileID = record.ID
	n.Size = record.Size
	n.UpdatedAt = time.Now().UTC()
	_, err = tx.ExecContext(ctx, `INSERT INTO storage.file_versions(file_id,registry_file_id,version_no,object_key,checksum,size_bytes,created_by,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, id, record.ID, n.Version, record.ObjectKey, record.Checksum, record.Size, owner, n.UpdatedAt)
	if err != nil {
		return n, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE storage.drive_nodes SET file_id=$2,deleted_at=NULL,updated_at=$3 WHERE id=$1`, id, n.FileID, n.UpdatedAt)
	if err != nil {
		return n, err
	}
	return n, tx.Commit()
}

func (s *Service) sqlDeleteNode(ctx context.Context, owner, id uuid.UUID) error {
	// Hide the node, keeping its immutable object versions downloadable from
	// history. Deleting one node must never invalidate another reference.
	result, err := s.db.ExecContext(ctx, `UPDATE storage.drive_nodes n SET deleted_at=now(),updated_at=now() FROM storage.drives d WHERE n.drive_id=d.id AND n.id=$1 AND d.owner_id=$2`, id, owner)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return ErrNotFound
	}
	return err
}

func qualifiedFileColumns(alias string) string {
	return alias + `.id::text,` + alias + `.category,COALESCE(` + alias + `.owner_id,'00000000-0000-0000-0000-000000000000'),` + alias + `.problem_slug,` + alias + `.path,` + alias + `.object_key,` + alias + `.content_type,COALESCE(` + alias + `.checksum_sha256,''),` + alias + `.size_bytes,` + alias + `.deleted_at IS NOT NULL,` + alias + `.created_at`
}
