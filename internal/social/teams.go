package social

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/store"
)

func teamAccess(ctx context.Context, tx *sql.Tx, actor, team uuid.UUID, manage bool) error {
	var kind, role string
	var active, admin bool
	if err := tx.QueryRowContext(ctx, `SELECT data->>'kind' FROM domain.domains WHERE parent_id='' AND id=$1 AND deleted_at IS NULL`, team.String()).Scan(&kind); err != nil {
		return missing(err)
	}
	if kind != "team" {
		return ErrNotFound
	}
	if err := tx.QueryRowContext(ctx, `SELECT is_active,role='admin' FROM auth.users WHERE id=$1`, actor).Scan(&active, &admin); err != nil {
		return missing(err)
	}
	if !active {
		return ErrForbidden
	}
	if admin {
		return nil
	}
	err := tx.QueryRowContext(ctx, `SELECT data#>>'{}' FROM domain.members m WHERE parent_id=$1 AND id=$2 AND deleted_at IS NULL AND NOT EXISTS(SELECT 1 FROM domain.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL)`, team.String(), actor.String()).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if manage && role != "admin" && role != "super_admin" && role != "owner" {
		return ErrForbidden
	}
	return nil
}

type Request struct {
	domain.JoinRequest
	DisplayName string `json:"displayName"`
}

func (s *Service) Requests(ctx context.Context, actor, team uuid.UUID, status string, page, size int) (Page[Request], error) {
	page, size = Bounds(page, size)
	out := Page[Request]{Items: []Request{}, Page: page, PageSize: size}
	if status != "pending" && status != "approved" && status != "rejected" && status != "blocked" {
		return out, ErrInvalid
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err = teamAccess(ctx, tx, actor, team, false); err != nil {
		return out, err
	}
	where := ` FROM domain.join_requests r WHERE parent_id=$1 AND deleted_at IS NULL AND data->>'status'=$2`
	if err = tx.QueryRowContext(ctx, `SELECT count(*)`+where, team.String(), status).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.data,COALESCE(u.display_name,'') FROM domain.join_requests r LEFT JOIN auth.users u ON u.id=(r.data->>'userId')::uuid WHERE r.parent_id=$1 AND r.deleted_at IS NULL AND r.data->>'status'=$2 ORDER BY r.data->>'createdAt',r.id LIMIT $3 OFFSET $4`, team.String(), status, size, (page-1)*size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var item Request
		if err = rows.Scan(&raw, &item.DisplayName); err != nil {
			return out, err
		}
		if err = json.Unmarshal(raw, &item.JoinRequest); err != nil {
			return out, err
		}
		out.Items = append(out.Items, item)
	}
	return out, rows.Err()
}
func (s *Service) Decide(ctx context.Context, actor, team, request uuid.UUID, decision, reason string) error {
	if decision != "approved" && decision != "rejected" && decision != "blocked" || !validText(reason, 2048) {
		return ErrInvalid
	}
	u, err := store.BeginUnit(s.DB, ctx, true, actor, "team_application_"+decision, reason)
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	if err = teamAccess(ctx, u.Tx, actor, team, true); err != nil {
		return err
	}
	var user uuid.UUID
	if err = u.Tx.QueryRowContext(ctx, `SELECT id::uuid FROM domain.join_requests WHERE parent_id=$1 AND data->>'id'=$2 AND deleted_at IS NULL`, team.String(), request.String()).Scan(&user); err != nil {
		return missing(err)
	}
	row, err := u.LoadOne("domain.join_requests", team.String(), user.String())
	if err != nil {
		return err
	}
	item, err := store.DecodeRow[domain.JoinRequest](row)
	if err != nil {
		return err
	}
	if item.Status != "pending" {
		return ErrConflict
	}
	var active, admin, blacklisted bool
	if err = u.Tx.QueryRowContext(ctx, `SELECT is_active,role='admin',EXISTS(SELECT 1 FROM domain.blacklists WHERE parent_id=$2 AND id=$3 AND deleted_at IS NULL) FROM auth.users WHERE id=$1`, user, team.String(), user.String()).Scan(&active, &admin, &blacklisted); err != nil {
		return missing(err)
	}
	if decision == "approved" && (!active || blacklisted) {
		return ErrForbidden
	}
	member, memberErr := u.LoadOne("domain.members", team.String(), user.String())
	if memberErr != nil && !errors.Is(memberErr, sql.ErrNoRows) {
		return memberErr
	}
	if decision == "blocked" {
		if admin || memberErr == nil {
			return ErrForbidden
		}
	}
	now := time.Now().UTC()
	item.Status = decision
	item.DecidedBy = actor
	item.DecidedAt = &now
	rows := []store.Row{store.NewRow("domain.join_requests", team.String(), user.String(), item)}
	if memberErr == nil {
		rows = append(rows, member)
	} else if decision == "approved" {
		rows = append(rows, store.NewRow("domain.members", team.String(), user.String(), domain.RoleMember))
	}
	if decision == "blocked" {
		if _, err = u.LoadOne("domain.blacklists", team.String(), user.String()); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		rows = append(rows, store.NewRow("domain.blacklists", team.String(), user.String(), domain.BlacklistEntry{DomainID: team, UserID: user, Reason: strings.TrimSpace(reason), AddedBy: actor, CreatedAt: now}))
	}
	return u.Save(rows)
}

type Invitation struct {
	ID        uuid.UUID `json:"id"`
	TeamID    uuid.UUID `json:"teamId"`
	TeamName  string    `json:"teamName"`
	Version   int       `json:"version"`
	Enabled   bool      `json:"enabled"`
	MaxUses   int       `json:"maxUses"`
	Uses      int       `json:"uses"`
	ExpiresAt time.Time `json:"expiresAt"`
	CreatedAt time.Time `json:"createdAt"`
}

const inviteSelect = `SELECT i.id,i.team_id,d.data->>'name',i.revision_no,r.enabled,r.max_uses,i.uses,r.expires_at,i.created_at FROM domain.team_invitations i JOIN domain.team_invitation_revisions r ON r.invitation_id=i.id AND r.revision_no=i.revision_no JOIN domain.domains d ON d.parent_id='' AND d.id=i.team_id AND d.deleted_at IS NULL `

func scanInvitation(row scanner) (Invitation, error) {
	var i Invitation
	err := row.Scan(&i.ID, &i.TeamID, &i.TeamName, &i.Version, &i.Enabled, &i.MaxUses, &i.Uses, &i.ExpiresAt, &i.CreatedAt)
	return i, missing(err)
}
func (s *Service) Invitation(ctx context.Context, id uuid.UUID) (Invitation, error) {
	return scanInvitation(s.DB.QueryRowContext(ctx, inviteSelect+`WHERE i.id=$1`, id))
}
func (s *Service) Invitations(ctx context.Context, actor, team uuid.UUID, page, size int) (Page[Invitation], error) {
	page, size = Bounds(page, size)
	out := Page[Invitation]{Items: []Invitation{}, Page: page, PageSize: size}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err = teamAccess(ctx, tx, actor, team, true); err != nil {
		return out, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM domain.team_invitations WHERE team_id=$1`, team.String()).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, inviteSelect+`WHERE i.team_id=$1 ORDER BY i.created_at DESC,i.id DESC LIMIT $2 OFFSET $3`, team.String(), size, (page-1)*size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		i, err := scanInvitation(rows)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, i)
	}
	return out, rows.Err()
}
func (s *Service) WriteInvitation(ctx context.Context, actor, team, id uuid.UUID, expected, maxUses int, expires time.Time, enabled bool) (Invitation, error) {
	if maxUses < 1 || maxUses > 10000 || enabled && expires.Before(time.Now()) || expires.IsZero() || expires.After(time.Now().Add(90*24*time.Hour)) {
		return Invitation{}, ErrInvalid
	}
	u, err := store.BeginUnit(s.DB, ctx, true, actor, "team_invitation_write", "")
	if err != nil {
		return Invitation{}, err
	}
	defer u.Tx.Rollback()
	if err = teamAccess(ctx, u.Tx, actor, team, true); err != nil {
		return Invitation{}, err
	}
	version := 1
	if id == uuid.Nil {
		if expected != 0 {
			return Invitation{}, ErrConflict
		}
		id = uuid.New()
		_, err = u.Tx.ExecContext(ctx, `INSERT INTO domain.team_invitations(id,team_id,created_by)VALUES($1,$2,$3)`, id, team.String(), actor)
	} else {
		if err = u.Tx.QueryRowContext(ctx, `SELECT revision_no FROM domain.team_invitations WHERE id=$1 AND team_id=$2 FOR UPDATE`, id, team.String()).Scan(&version); err != nil {
			return Invitation{}, missing(err)
		}
		if version != expected {
			return Invitation{}, ErrConflict
		}
		version++
		_, err = u.Tx.ExecContext(ctx, `UPDATE domain.team_invitations SET revision_no=$2 WHERE id=$1`, id, version)
	}
	if err != nil {
		return Invitation{}, err
	}
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO domain.team_invitation_revisions(invitation_id,revision_no,enabled,max_uses,expires_at,changed_by)VALUES($1,$2,$3,$4,$5,$6)`, id, version, enabled, maxUses, expires, actor); err != nil {
		return Invitation{}, err
	}
	if err = event(ctx, u.Tx, actor, "team", "team_invitation_write", id.String(), map[string]any{"version": version, "enabled": enabled}); err != nil {
		return Invitation{}, err
	}
	item, err := scanInvitation(u.Tx.QueryRowContext(ctx, inviteSelect+`WHERE i.id=$1`, id))
	if err != nil {
		return item, err
	}
	return item, u.Tx.Commit()
}
func (s *Service) AcceptInvitation(ctx context.Context, actor, id uuid.UUID) (uuid.UUID, error) {
	u, err := store.BeginUnit(s.DB, ctx, true, actor, "team_invitation_accept", "")
	if err != nil {
		return uuid.Nil, err
	}
	defer u.Tx.Rollback()
	i, err := scanInvitation(u.Tx.QueryRowContext(ctx, inviteSelect+`WHERE i.id=$1 FOR UPDATE OF i`, id))
	if err != nil {
		return uuid.Nil, err
	}
	var active, blacklisted bool
	if err = u.Tx.QueryRowContext(ctx, `SELECT is_active,EXISTS(SELECT 1 FROM domain.blacklists WHERE parent_id=$2 AND id=$3 AND deleted_at IS NULL) FROM auth.users WHERE id=$1`, actor, i.TeamID.String(), actor.String()).Scan(&active, &blacklisted); err != nil {
		return uuid.Nil, missing(err)
	}
	if !active || blacklisted {
		return uuid.Nil, ErrForbidden
	}
	if !i.Enabled || !i.ExpiresAt.After(time.Now()) {
		return uuid.Nil, ErrForbidden
	}
	if _, err = u.LoadOne("domain.members", i.TeamID.String(), actor.String()); err == nil {
		return i.TeamID, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, err
	}
	if i.Uses >= i.MaxUses {
		return uuid.Nil, ErrForbidden
	}
	if _, err = u.Tx.ExecContext(ctx, `UPDATE domain.team_invitations SET uses=uses+1 WHERE id=$1`, id); err != nil {
		return uuid.Nil, err
	}
	rows := []store.Row{store.NewRow("domain.members", i.TeamID.String(), actor.String(), domain.RoleMember)}
	if request, loadErr := u.LoadOne("domain.join_requests", i.TeamID.String(), actor.String()); loadErr == nil {
		item, err := store.DecodeRow[domain.JoinRequest](request)
		if err != nil {
			return uuid.Nil, err
		}
		if item.Status == "pending" {
			now := time.Now().UTC()
			item.Status = "approved"
			item.DecidedBy = actor
			item.DecidedAt = &now
		}
		rows = append(rows, store.NewRow("domain.join_requests", i.TeamID.String(), actor.String(), item))
	} else if !errors.Is(loadErr, sql.ErrNoRows) {
		return uuid.Nil, loadErr
	}
	if err = event(ctx, u.Tx, actor, "team", "team_invitation_accept", id.String(), map[string]any{"teamId": i.TeamID}); err != nil {
		return uuid.Nil, err
	}
	return i.TeamID, u.Save(rows)
}
