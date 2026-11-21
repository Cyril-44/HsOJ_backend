package social

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

func teamAccess(ctx context.Context, tx *sql.Tx, actor, team uuid.UUID, manage bool) error {
	var role string
	var active, admin bool
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM team.teams WHERE parent_id='' AND id=$1 AND deleted_at IS NULL)`, team.String()).Scan(&exists); err != nil {
		return missing(err)
	}
	if !exists {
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
	err := tx.QueryRowContext(ctx, `SELECT data#>>'{}' FROM team.members m WHERE parent_id=$1 AND id=$2 AND deleted_at IS NULL AND NOT EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL)`, team.String(), actor.String()).Scan(&role)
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
	ID          uuid.UUID  `json:"id"`
	TeamID      uuid.UUID  `json:"teamId"`
	UserID      uuid.UUID  `json:"userId"`
	Status      string     `json:"status"`
	Message     string     `json:"message,omitempty"`
	DecidedBy   uuid.UUID  `json:"decidedBy,omitempty"`
	DecidedAt   *time.Time `json:"decidedAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	DisplayName string     `json:"displayName"`
}

type joinRequestData struct {
	ID        uuid.UUID  `json:"id"`
	TeamID    uuid.UUID  `json:"teamId"`
	UserID    uuid.UUID  `json:"userId"`
	Status    string     `json:"status"`
	Message   string     `json:"message,omitempty"`
	DecidedBy uuid.UUID  `json:"decidedBy,omitempty"`
	DecidedAt *time.Time `json:"decidedAt,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
}

type teamBlacklistEntry struct {
	TeamID    uuid.UUID `json:"teamId"`
	UserID    uuid.UUID `json:"userId"`
	Reason    string    `json:"reason"`
	AddedBy   uuid.UUID `json:"addedBy"`
	CreatedAt time.Time `json:"createdAt"`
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
	where := ` FROM team.join_requests r WHERE parent_id=$1 AND deleted_at IS NULL AND data->>'status'=$2`
	if err = tx.QueryRowContext(ctx, `SELECT count(*)`+where, team.String(), status).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.data,COALESCE(u.display_name,'') FROM team.join_requests r LEFT JOIN auth.users u ON u.id=(r.data->>'userId')::uuid WHERE r.parent_id=$1 AND r.deleted_at IS NULL AND r.data->>'status'=$2 ORDER BY r.data->>'createdAt',r.id LIMIT $3 OFFSET $4`, team.String(), status, size, (page-1)*size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var item Request
		var displayName string
		if err = rows.Scan(&raw, &displayName); err != nil {
			return out, err
		}
		if err = json.Unmarshal(raw, &item); err != nil {
			return out, err
		}
		item.TeamID = team
		item.DisplayName = displayName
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
	if err = u.Tx.QueryRowContext(ctx, `SELECT id::uuid FROM team.join_requests WHERE parent_id=$1 AND data->>'id'=$2 AND deleted_at IS NULL`, team.String(), request.String()).Scan(&user); err != nil {
		return missing(err)
	}
	row, err := u.LoadOne("team.join_requests", team.String(), user.String())
	if err != nil {
		return err
	}
	item, err := store.DecodeRow[joinRequestData](row)
	if err != nil {
		return err
	}
	if item.Status != "pending" {
		return ErrConflict
	}
	var active, admin, blacklisted bool
	if err = u.Tx.QueryRowContext(ctx, `SELECT is_active,role='admin',EXISTS(SELECT 1 FROM team.blacklists WHERE parent_id=$2 AND id=$3 AND deleted_at IS NULL) FROM auth.users WHERE id=$1`, user, team.String(), user.String()).Scan(&active, &admin, &blacklisted); err != nil {
		return missing(err)
	}
	if decision == "approved" && (!active || blacklisted) {
		return ErrForbidden
	}
	member, memberErr := u.LoadOne("team.members", team.String(), user.String())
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
	item.TeamID = team
	item.DecidedBy = actor
	item.DecidedAt = &now
	rows := []store.Row{store.NewRow("team.join_requests", team.String(), user.String(), item)}
	if memberErr == nil {
		rows = append(rows, member)
	} else if decision == "approved" {
		rows = append(rows, store.NewRow("team.members", team.String(), user.String(), teamModel.RoleMember))
	}
	if decision == "blocked" {
		if _, err = u.LoadOne("team.blacklists", team.String(), user.String()); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		rows = append(rows, store.NewRow("team.blacklists", team.String(), user.String(), teamBlacklistEntry{TeamID: team, UserID: user, Reason: strings.TrimSpace(reason), AddedBy: actor, CreatedAt: now}))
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

const inviteSelect = `SELECT i.id,i.team_id,d.data->>'name',i.version,i.enabled,i.max_uses,i.uses,i.expires_at,i.created_at FROM team.invitations i JOIN team.teams d ON d.parent_id='' AND d.id=i.team_id AND d.deleted_at IS NULL `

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
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM team.invitations WHERE team_id=$1`, team.String()).Scan(&out.Total); err != nil {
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
		_, err = u.Tx.ExecContext(ctx, `INSERT INTO team.invitations(id,team_id,created_by,version,enabled,max_uses,expires_at,uses,created_at) VALUES($1,$2,$3,1,$4,$5,$6,0,now())`, id, team.String(), actor, enabled, maxUses, expires)
	} else {
		if err = u.Tx.QueryRowContext(ctx, `SELECT version FROM team.invitations WHERE id=$1 AND team_id=$2 FOR UPDATE`, id, team.String()).Scan(&version); err != nil {
			return Invitation{}, missing(err)
		}
		if version != expected {
			return Invitation{}, ErrConflict
		}
		version++
		_, err = u.Tx.ExecContext(ctx, `UPDATE team.invitations SET version=$2,enabled=$3,max_uses=$4,expires_at=$5 WHERE id=$1`, id, version, enabled, maxUses, expires)
	}
	if err != nil {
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
	if err = u.Tx.QueryRowContext(ctx, `SELECT is_active,EXISTS(SELECT 1 FROM team.blacklists WHERE parent_id=$2 AND id=$3 AND deleted_at IS NULL) FROM auth.users WHERE id=$1`, actor, i.TeamID.String(), actor.String()).Scan(&active, &blacklisted); err != nil {
		return uuid.Nil, missing(err)
	}
	if !active || blacklisted {
		return uuid.Nil, ErrForbidden
	}
	if !i.Enabled || !i.ExpiresAt.After(time.Now()) {
		return uuid.Nil, ErrForbidden
	}
	if _, err = u.LoadOne("team.members", i.TeamID.String(), actor.String()); err == nil {
		return i.TeamID, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, err
	}
	if i.Uses >= i.MaxUses {
		return uuid.Nil, ErrForbidden
	}
	if _, err = u.Tx.ExecContext(ctx, `UPDATE team.invitations SET uses=uses+1 WHERE id=$1`, id); err != nil {
		return uuid.Nil, err
	}
	rows := []store.Row{store.NewRow("team.members", i.TeamID.String(), actor.String(), teamModel.RoleMember)}
	if request, loadErr := u.LoadOne("team.join_requests", i.TeamID.String(), actor.String()); loadErr == nil {
		item, err := store.DecodeRow[joinRequestData](request)
		if err != nil {
			return uuid.Nil, err
		}
		if item.Status == "pending" {
			now := time.Now().UTC()
			item.Status = "approved"
			item.DecidedBy = actor
			item.DecidedAt = &now
		}
		item.TeamID = i.TeamID
		rows = append(rows, store.NewRow("team.join_requests", i.TeamID.String(), actor.String(), item))
	} else if !errors.Is(loadErr, sql.ErrNoRows) {
		return uuid.Nil, loadErr
	}
	return i.TeamID, u.Save(rows)
}
