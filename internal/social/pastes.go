package social

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Paste struct {
	ID        uuid.UUID  `json:"id"`
	OwnerID   uuid.UUID  `json:"ownerId"`
	Version   int        `json:"version"`
	Body      string     `json:"body"`
	IsPublic  bool       `json:"isPublic"`
	Reason    string     `json:"reason,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
	DeletedAt *time.Time `json:"deletedAt,omitempty"`
	DeletedBy *uuid.UUID `json:"deletedBy,omitempty"`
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
	err := row.Scan(&p.ID, &p.OwnerID, &p.Version, &p.Body, &p.IsPublic, &p.Reason, &p.CreatedAt, &p.UpdatedAt, &p.DeletedAt, &p.DeletedBy)
	return p, missing(err)
}

const pasteColumns = `p.id,p.owner_id,r.revision_no,r.body,r.is_public,r.reason,p.created_at,r.created_at,p.deleted_at,p.deleted_by`
const pasteJoin = ` FROM content.pastes p JOIN content.paste_revisions r ON r.paste_id=p.id AND r.revision_no=p.revision_no `

func (s *Service) Paste(ctx context.Context, actor, id uuid.UUID, version int) (Paste, error) {
	if version == 0 {
		return scanPaste(s.DB.QueryRowContext(ctx, `SELECT `+pasteColumns+pasteJoin+`WHERE p.id=$1 AND p.deleted_at IS NULL AND (p.owner_id=$2 OR r.is_public)`, id, actor))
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
	where := ` WHERE p.deleted_at IS NULL AND (($2='mine' AND p.owner_id=$1) OR ($2='public' AND r.is_public)) AND ($3='' OR strpos(lower(r.body),lower($3))>0)`
	if err = tx.QueryRowContext(ctx, `SELECT count(*)`+pasteJoin+where, actor, scope, q).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.id,p.owner_id,r.revision_no,left(r.body,120),r.is_public,r.reason,p.created_at,r.created_at,p.deleted_at,p.deleted_by`+pasteJoin+where+` ORDER BY p.updated_at DESC,p.id DESC LIMIT $4 OFFSET $5`, actor, scope, q, size, (page-1)*size)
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
	p := Paste{ID: id, OwnerID: actor, CreatedAt: now}
	if id == uuid.Nil {
		if in.ExpectedVersion != 0 || in.RestoreVersion != 0 {
			return p, ErrInvalid
		}
		p.ID = uuid.New()
		if _, err = tx.ExecContext(ctx, `INSERT INTO content.pastes(id,owner_id,revision_no,created_at,updated_at)VALUES($1,$2,1,$3,$3)`, p.ID, actor, now); err != nil {
			return p, err
		}
	} else {
		if err = tx.QueryRowContext(ctx, `SELECT owner_id,revision_no,created_at,deleted_at,deleted_by FROM content.pastes WHERE id=$1 FOR UPDATE`, id).Scan(&p.OwnerID, &p.Version, &p.CreatedAt, &p.DeletedAt, &p.DeletedBy); err != nil {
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
			if err = tx.QueryRowContext(ctx, `SELECT body FROM content.paste_revisions WHERE paste_id=$1 AND revision_no=$2`, id, in.RestoreVersion).Scan(&in.Body); err != nil {
				return p, missing(err)
			}
			if err = tx.QueryRowContext(ctx, `SELECT is_public FROM content.paste_revisions WHERE paste_id=$1 AND revision_no=$2`, id, p.Version).Scan(&in.IsPublic); err != nil {
				return p, err
			}
		}
		var body string
		var public bool
		if err = tx.QueryRowContext(ctx, `SELECT body,is_public,reason,created_at FROM content.paste_revisions WHERE paste_id=$1 AND revision_no=$2`, id, p.Version).Scan(&body, &public, &p.Reason, &p.UpdatedAt); err != nil {
			return p, err
		}
		if body == in.Body && public == in.IsPublic && in.RestoreVersion == 0 {
			p.Body, p.IsPublic = body, public
			return p, nil
		}
	}
	if !validBody(in.Body, 1<<20) {
		return p, ErrInvalid
	}
	p.Version++
	p.Body = in.Body
	p.IsPublic = in.IsPublic
	p.Reason = strings.TrimSpace(in.Reason)
	p.UpdatedAt = now
	if _, err = tx.ExecContext(ctx, `INSERT INTO content.paste_revisions(paste_id,revision_no,body,is_public,reason,created_at)VALUES($1,$2,$3,$4,$5,$6)`, p.ID, p.Version, p.Body, p.IsPublic, p.Reason, now); err != nil {
		return p, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE content.pastes SET revision_no=$2,updated_at=$3 WHERE id=$1`, p.ID, p.Version, now); err != nil {
		return p, err
	}
	if err = event(ctx, tx, actor, "pastebin", "paste_save", p.ID.String(), map[string]any{"version": p.Version, "isPublic": p.IsPublic, "restoreVersion": in.RestoreVersion}); err != nil {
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
	if _, err = tx.ExecContext(ctx, `UPDATE content.pastes SET deleted_at=$2,deleted_by=$3,updated_at=$2 WHERE id=$1`, id, now, actor); err != nil {
		return Paste{}, err
	}
	if err = event(ctx, tx, actor, "pastebin", "paste_delete", id.String(), map[string]any{"version": version, "reason": reason}); err != nil {
		return Paste{}, err
	}
	p, err := scanPaste(tx.QueryRowContext(ctx, `SELECT `+pasteColumns+` FROM content.pastes p JOIN content.paste_revisions r ON r.paste_id=p.id AND r.revision_no=p.revision_no WHERE p.id=$1`, id))
	if err != nil {
		return Paste{}, err
	}
	return p, tx.Commit()
}

// RestorePaste appends a revision containing the latest body and reactivates
// the paste. Authorization is enforced by the platform-admin route.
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
	var public bool
	if err = tx.QueryRowContext(ctx, `SELECT body,is_public FROM content.paste_revisions WHERE paste_id=$1 AND revision_no=$2`, id, version).Scan(&body, &public); err != nil {
		return Paste{}, err
	}
	now := time.Now().UTC()
	version++
	if _, err = tx.ExecContext(ctx, `INSERT INTO content.paste_revisions(paste_id,revision_no,body,is_public,reason,created_at)VALUES($1,$2,$3,$4,$5,$6)`, id, version, body, public, reason, now); err != nil {
		return Paste{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE content.pastes SET revision_no=$2,updated_at=$3,deleted_at=NULL,deleted_by=NULL WHERE id=$1`, id, version, now); err != nil {
		return Paste{}, err
	}
	if err = event(ctx, tx, actor, "pastebin", "paste_restore", id.String(), map[string]any{"version": version, "reason": reason}); err != nil {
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
		if err = rows.Scan(&p.ID, &p.OwnerID, &p.Version, &p.Body, &p.IsPublic, &p.Reason, &p.CreatedAt, &p.UpdatedAt, &p.DeletedAt, &p.DeletedBy); err != nil {
			return out, err
		}
		out.Items = append(out.Items, p)
	}
	return out, rows.Err()
}
