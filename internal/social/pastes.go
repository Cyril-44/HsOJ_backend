package social

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/team"
)

type Paste struct {
	ID            uuid.UUID  `json:"id"`
	OwnerID       uuid.UUID  `json:"ownerId"`
	Version       int        `json:"version"`
	Body          string     `json:"body"`
	IsPublic      bool       `json:"isPublic"`
	Reason        string     `json:"reason,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
	DeletedAt     *time.Time `json:"deletedAt,omitempty"`
	DeletedBy     *uuid.UUID `json:"deletedBy,omitempty"`
	DeletedReason string     `json:"deletedReason,omitempty"`
}
type PasteInput struct {
	ExpectedVersion int    `json:"expectedVersion"`
	Body            string `json:"body"`
	IsPublic        bool   `json:"isPublic"`
	RestoreVersion  int    `json:"restoreVersion"`
	Reason          string `json:"reason"`
}
type scanner interface{ Scan(...any) error }

func scanPaste(row scanner) (Paste, error) {
	var p Paste
	err := row.Scan(&p.ID, &p.OwnerID, &p.Version, &p.Body, &p.IsPublic, &p.Reason, &p.CreatedAt, &p.UpdatedAt, &p.DeletedAt, &p.DeletedBy, &p.DeletedReason)
	return p, missing(err)
}

const pasteColumns = `p.id,p.owner_id,r.revision_no,r.body,p.is_public,r.reason,p.created_at,r.created_at,p.deleted_at,p.deleted_by,p.deleted_reason`
const pasteJoin = ` FROM content.pastes p JOIN content.paste_revisions r ON r.paste_id=p.id AND r.revision_no=p.revision_no `

func (s *Service) Paste(ctx context.Context, actor, id uuid.UUID, version int) (Paste, error) {
	if version == 0 {
		return scanPaste(s.DB.QueryRowContext(ctx, `SELECT `+pasteColumns+pasteJoin+`WHERE p.id=$1 AND p.deleted_at IS NULL AND (p.owner_id=$2 OR p.is_public)`, id, actor))
	}
	return scanPaste(s.DB.QueryRowContext(ctx, `SELECT `+pasteColumns+` FROM content.pastes p JOIN content.paste_revisions r ON r.paste_id=p.id WHERE p.id=$1 AND p.owner_id=$2 AND p.deleted_at IS NULL AND r.revision_no=$3`, id, actor, version))
}
func (s *Service) Pastes(ctx context.Context, actor uuid.UUID, scope, q string, page, size int) (Page[Paste], error) {
	page, size = Bounds(page, size)
	out := Page[Paste]{Items: []Paste{}, Page: page, PageSize: size}
	if (scope != "mine" && scope != "public") || !validText(q, 128) {
		return out, ErrInvalid
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	where := ` WHERE p.deleted_at IS NULL AND (($2='mine' AND p.owner_id=$1) OR ($2='public' AND p.is_public)) AND ($3='' OR strpos(lower(r.body),lower($3))>0)`
	if err = tx.QueryRowContext(ctx, `SELECT count(*)`+pasteJoin+where, actor, scope, q).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.id,p.owner_id,r.revision_no,left(r.body,120),p.is_public,r.reason,p.created_at,r.created_at,p.deleted_at,p.deleted_by,p.deleted_reason`+pasteJoin+where+` ORDER BY p.updated_at DESC,p.id DESC LIMIT $4 OFFSET $5`, actor, scope, q, size, (page-1)*size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanPaste(rows)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, p)
	}
	return out, rows.Err()
}
func (s *Service) SavePaste(ctx context.Context, actor, id uuid.UUID, in PasteInput) (Paste, error) {
	if !validText(in.Reason, 2048) || in.ExpectedVersion < 0 || in.RestoreVersion < 0 {
		return Paste{}, ErrInvalid
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Paste{}, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	p := Paste{ID: id, OwnerID: actor, IsPublic: in.IsPublic, CreatedAt: now}
	if id == uuid.Nil {
		if in.ExpectedVersion != 0 || in.RestoreVersion != 0 {
			return p, ErrInvalid
		}
		p.ID = uuid.New()
		if _, err = tx.ExecContext(ctx, `INSERT INTO content.pastes(id,owner_id,revision_no,is_public,created_at,updated_at)VALUES($1,$2,1,$3,$4,$4)`, p.ID, actor, in.IsPublic, now); err != nil {
			return p, err
		}
	} else {
		if err = tx.QueryRowContext(ctx, `SELECT owner_id,revision_no,is_public,created_at,deleted_at,deleted_by,deleted_reason FROM content.pastes WHERE id=$1 FOR UPDATE`, id).Scan(&p.OwnerID, &p.Version, &p.IsPublic, &p.CreatedAt, &p.DeletedAt, &p.DeletedBy, &p.DeletedReason); err != nil {
			return p, missing(err)
		}
		if p.DeletedAt != nil {
			return p, ErrNotFound
		}
		if p.OwnerID != actor {
			return p, ErrForbidden
		}
		if p.Version != in.ExpectedVersion {
			return p, ErrConflict
		}
		if in.RestoreVersion > 0 {
			// Restoring a body revision never rolls back the current ACL.
			in.IsPublic = p.IsPublic
			if err = tx.QueryRowContext(ctx, `SELECT body FROM content.paste_revisions WHERE paste_id=$1 AND revision_no=$2`, id, in.RestoreVersion).Scan(&in.Body); err != nil {
				return p, missing(err)
			}
		}
		var body string
		if err = tx.QueryRowContext(ctx, `SELECT body,reason,created_at FROM content.paste_revisions WHERE paste_id=$1 AND revision_no=$2`, id, p.Version).Scan(&body, &p.Reason, &p.UpdatedAt); err != nil {
			return p, err
		}
		p.Body = body
		if in.Body == "" && in.RestoreVersion == 0 {
			in.Body = body
		}
		if body == in.Body && p.IsPublic == in.IsPublic {
			return p, nil
		}
		contentChanged := body != in.Body
		if !contentChanged {
			if _, err = tx.ExecContext(ctx, `UPDATE content.pastes SET is_public=$2,updated_at=$3 WHERE id=$1`, p.ID, in.IsPublic, now); err != nil {
				return p, err
			}
			p.IsPublic, p.UpdatedAt = in.IsPublic, now
			return p, tx.Commit()
		}
		p.IsPublic = in.IsPublic
	}
	if !validBody(in.Body, 1<<20) {
		return p, ErrInvalid
	}
	p.Version++
	p.Body = in.Body
	p.IsPublic = in.IsPublic
	p.Reason = strings.TrimSpace(in.Reason)
	p.UpdatedAt = now
	if _, err = tx.ExecContext(ctx, `INSERT INTO content.paste_revisions(paste_id,revision_no,body,reason,created_at)VALUES($1,$2,$3,$4,$5)`, p.ID, p.Version, p.Body, p.Reason, now); err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE content.pastes SET revision_no=$2,is_public=$3,updated_at=$4 WHERE id=$1`, p.ID, p.Version, p.IsPublic, now); err != nil {
		return p, err
	}
	return p, tx.Commit()
}

// DeletePaste hides a paste and all of its history while retaining every
// immutable revision. A reason and current version are required to prevent
// accidental deletion of a concurrently edited paste.
func (s *Service) DeletePaste(ctx context.Context, actor, id uuid.UUID, expected int, reason string) (Paste, error) {
	reason = strings.TrimSpace(reason)
	if expected < 1 || reason == "" || !validText(reason, 2048) {
		return Paste{}, ErrInvalid
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Paste{}, err
	}
	defer tx.Rollback()
	var owner uuid.UUID
	var version int
	var deleted *time.Time
	if err = tx.QueryRowContext(ctx, `SELECT owner_id,revision_no,deleted_at FROM content.pastes WHERE id=$1 FOR UPDATE`, id).Scan(&owner, &version, &deleted); err != nil {
		return Paste{}, missing(err)
	}
	if owner != actor {
		return Paste{}, ErrForbidden
	}
	if deleted != nil {
		return Paste{}, ErrNotFound
	}
	if version != expected {
		return Paste{}, ErrConflict
	}
	now := time.Now().UTC()
	if _, err = tx.ExecContext(ctx, `UPDATE content.pastes SET deleted_at=$2,deleted_by=$3,deleted_reason=$4,updated_at=$2 WHERE id=$1`, id, now, actor, reason); err != nil {
		return Paste{}, err
	}
	p, err := scanPaste(tx.QueryRowContext(ctx, `SELECT `+pasteColumns+` FROM content.pastes p JOIN content.paste_revisions r ON r.paste_id=p.id AND r.revision_no=p.revision_no WHERE p.id=$1`, id))
	if err != nil {
		return Paste{}, err
	}
	return p, tx.Commit()
}

// RestorePaste appends a revision containing the latest body and reactivates
// the paste. Authorization is checked against the current site trash grant.
func (s *Service) RestorePaste(ctx context.Context, actor, id uuid.UUID, expected int, reason string) (Paste, error) {
	reason = strings.TrimSpace(reason)
	if expected < 1 || reason == "" || !validText(reason, 2048) {
		return Paste{}, ErrInvalid
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Paste{}, err
	}
	defer tx.Rollback()
	allowed, err := team.HasAdminPermission(ctx, tx, actor, "admin.trash.manage")
	if err != nil {
		return Paste{}, err
	}
	if !allowed {
		return Paste{}, ErrForbidden
	}
	var owner uuid.UUID
	var version int
	var deleted *time.Time
	if err = tx.QueryRowContext(ctx, `SELECT owner_id,revision_no,deleted_at FROM content.pastes WHERE id=$1 FOR UPDATE`, id).Scan(&owner, &version, &deleted); err != nil {
		return Paste{}, missing(err)
	}
	if deleted == nil {
		return Paste{}, ErrConflict
	}
	if version != expected {
		return Paste{}, ErrConflict
	}
	var body string
	if err = tx.QueryRowContext(ctx, `SELECT body FROM content.paste_revisions WHERE paste_id=$1 AND revision_no=$2`, id, version).Scan(&body); err != nil {
		return Paste{}, err
	}
	now := time.Now().UTC()
	version++
	if _, err = tx.ExecContext(ctx, `INSERT INTO content.paste_revisions(paste_id,revision_no,body,reason,created_at)VALUES($1,$2,$3,$4,$5)`, id, version, body, reason, now); err != nil {
		return Paste{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE content.pastes SET revision_no=$2,updated_at=$3,deleted_at=NULL,deleted_by=NULL,deleted_reason='' WHERE id=$1`, id, version, now); err != nil {
		return Paste{}, err
	}
	p, err := scanPaste(tx.QueryRowContext(ctx, `SELECT `+pasteColumns+` FROM content.pastes p JOIN content.paste_revisions r ON r.paste_id=p.id AND r.revision_no=p.revision_no WHERE p.id=$1`, id))
	if err != nil {
		return Paste{}, err
	}
	return p, tx.Commit()
}
func (s *Service) PasteHistory(ctx context.Context, actor, id uuid.UUID, page, size int) (Page[Paste], error) {
	page, size = Bounds(page, size)
	out := Page[Paste]{Items: []Paste{}, Page: page, PageSize: size}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var allowed bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM content.pastes WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL)`, id, actor).Scan(&allowed); err != nil {
		return out, err
	}
	if !allowed {
		return out, ErrNotFound
	}
	from := ` FROM content.pastes p JOIN content.paste_revisions r ON r.paste_id=p.id WHERE p.id=$1 AND p.owner_id=$2 AND p.deleted_at IS NULL`
	if err = tx.QueryRowContext(ctx, `SELECT count(*)`+from, id, actor).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+pasteColumns+from+` ORDER BY r.revision_no DESC LIMIT $3 OFFSET $4`, id, actor, size, (page-1)*size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var p Paste
		if err = rows.Scan(&p.ID, &p.OwnerID, &p.Version, &p.Body, &p.IsPublic, &p.Reason, &p.CreatedAt, &p.UpdatedAt, &p.DeletedAt, &p.DeletedBy, &p.DeletedReason); err != nil {
			return out, err
		}
		out.Items = append(out.Items, p)
	}
	return out, rows.Err()
}
