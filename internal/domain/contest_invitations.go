package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"hsoj/internal/store"
)

var ErrContestInvitation = errors.New("contest invitation unavailable")
var ErrInvitationPassword = errors.New("invalid invitation password")
var ErrInvitationRate = errors.New("too many invitation attempts")

type ContestInvitation struct {
	ID        uuid.UUID  `json:"id"`
	ContestID uuid.UUID  `json:"contestId"`
	Revision  int        `json:"revision"`
	Disabled  bool       `json:"disabled"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	CreatedBy uuid.UUID  `json:"createdBy"`
	CreatedAt time.Time  `json:"createdAt"`
}
type ContestInvitationChange struct {
	ExpectedRevision int        `json:"expectedRevision"`
	Password         string     `json:"password,omitempty"`
	Disabled         bool       `json:"disabled"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
	Reason           string     `json:"reason"`
}

func contestAccessAdmin(ctx context.Context, tx *sql.Tx, actor, id uuid.UUID) bool {
	var allowed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM domain.contests c JOIN auth.users a ON a.id=$2 WHERE c.id=$1 AND c.deleted_at IS NULL AND COALESCE(c.data->>'deletedAt','')='' AND a.is_active AND (c.data->>'createdBy'=$2::text OR a.role='admin'))`, id.String(), actor).Scan(&allowed)
	return err == nil && allowed
}
func contestAccessAudit(ctx context.Context, tx *sql.Tx, actor, id uuid.UUID, action, reason string, detail any) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) VALUES($1,'contest',$2,$3,'contest',$4,$2,$5,$6)`, uuid.New(), action, actor, id.String(), reason, raw)
	return err
}
func (s *Service) CreateContestInvitation(ctx context.Context, actor, id uuid.UUID, input ContestInvitationChange) (ContestInvitation, error) {
	if s.db == nil {
		return ContestInvitation{}, ErrInvalidInput
	}
	if len(input.Password) < 8 || len(input.Password) > 72 || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 || input.ExpiresAt != nil && !input.ExpiresAt.After(time.Now()) {
		return ContestInvitation{}, ErrInvalidInput
	}
	if acl, err := s.ContestAccess(actor, id, time.Now()); err != nil || !acl.AssignPermissions {
		return ContestInvitation{}, ErrForbidden
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	if err != nil {
		return ContestInvitation{}, ErrInvalidInput
	}
	u, err := store.BeginUnit(s.db, ctx, true, actor, "ContestInvitationCreate", input.Reason)
	if err != nil {
		return ContestInvitation{}, err
	}
	defer u.Tx.Rollback()
	if !contestAccessAdmin(ctx, u.Tx, actor, id) {
		return ContestInvitation{}, ErrForbidden
	}
	out := ContestInvitation{ID: uuid.New(), ContestID: id, Revision: 1, Disabled: input.Disabled, ExpiresAt: input.ExpiresAt, CreatedBy: actor, CreatedAt: time.Now().UTC()}
	revision := uuid.New()
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO domain.contest_invitation_revisions(id,invitation_id,revision_no,password_hash,disabled,expires_at,changed_by,reason,created_at) VALUES($1,$2,1,$3,$8,$4,$5,$6,$7)`, revision, out.ID, string(hash), out.ExpiresAt, actor, input.Reason, out.CreatedAt, out.Disabled); err != nil {
		return out, err
	}
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO domain.contest_invitations(id,contest_id,current_revision_id,created_by,created_at) VALUES($1,$2,$3,$4,$5)`, out.ID, id.String(), revision, actor, out.CreatedAt); err != nil {
		return out, err
	}
	if err = contestAccessAudit(ctx, u.Tx, actor, id, "ContestInvitationCreate", input.Reason, out); err != nil {
		return out, err
	}
	return out, u.Save(nil)
}
func (s *Service) ContestInvitations(ctx context.Context, actor, id uuid.UUID, page int) ([]ContestInvitation, int, error) {
	acl, err := s.ContestAccess(actor, id, time.Now())
	if err != nil || !acl.AssignPermissions {
		return nil, 0, ErrForbidden
	}
	if s.db == nil {
		return []ContestInvitation{}, 0, nil
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM domain.contest_invitations WHERE contest_id=$1`, id.String()).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT i.id,r.revision_no,r.disabled,r.expires_at,i.created_by,i.created_at FROM domain.contest_invitations i JOIN domain.contest_invitation_revisions r ON r.id=i.current_revision_id WHERE i.contest_id=$1 ORDER BY i.created_at DESC, i.id LIMIT 20 OFFSET $2`, id.String(), (max(1, page)-1)*20)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []ContestInvitation{}
	for rows.Next() {
		v := ContestInvitation{ContestID: id}
		if err := rows.Scan(&v.ID, &v.Revision, &v.Disabled, &v.ExpiresAt, &v.CreatedBy, &v.CreatedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, v)
	}
	return out, total, rows.Err()
}
func (s *Service) UpdateContestInvitation(ctx context.Context, actor, id, invitation uuid.UUID, input ContestInvitationChange) (ContestInvitation, error) {
	if s.db == nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		return ContestInvitation{}, ErrInvalidInput
	}
	if acl, err := s.ContestAccess(actor, id, time.Now()); err != nil || !acl.AssignPermissions {
		return ContestInvitation{}, ErrForbidden
	}
	var newHash []byte
	var err error
	if input.Password != "" {
		if len(input.Password) < 8 || len(input.Password) > 72 {
			return ContestInvitation{}, ErrInvalidInput
		}
		newHash, err = bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
		if err != nil {
			return ContestInvitation{}, err
		}
	}
	u, err := store.BeginUnit(s.db, ctx, true, actor, "ContestInvitationUpdate", input.Reason)
	if err != nil {
		return ContestInvitation{}, err
	}
	defer u.Tx.Rollback()
	if !contestAccessAdmin(ctx, u.Tx, actor, id) {
		return ContestInvitation{}, ErrForbidden
	}
	out := ContestInvitation{ID: invitation, ContestID: id}
	var hash string
	err = u.Tx.QueryRowContext(ctx, `SELECT r.revision_no,r.password_hash,i.created_by,i.created_at FROM domain.contest_invitations i JOIN domain.contest_invitation_revisions r ON r.id=i.current_revision_id WHERE i.id=$1 AND i.contest_id=$2`, invitation, id.String()).Scan(&out.Revision, &hash, &out.CreatedBy, &out.CreatedAt)
	if err != nil {
		return out, ErrContestInvitation
	}
	if input.ExpectedRevision != out.Revision {
		return out, ErrContestACLConflict
	}
	if len(newHash) > 0 {
		hash = string(newHash)
	}
	out.Revision++
	out.Disabled = input.Disabled
	out.ExpiresAt = input.ExpiresAt
	revision := uuid.New()
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO domain.contest_invitation_revisions(id,invitation_id,revision_no,password_hash,disabled,expires_at,changed_by,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,now())`, revision, invitation, out.Revision, hash, out.Disabled, out.ExpiresAt, actor, input.Reason); err != nil {
		return out, err
	}
	if _, err = u.Tx.ExecContext(ctx, `UPDATE domain.contest_invitations SET current_revision_id=$2 WHERE id=$1`, invitation, revision); err != nil {
		return out, err
	}
	if err = contestAccessAudit(ctx, u.Tx, actor, id, "ContestInvitationUpdate", input.Reason, out); err != nil {
		return out, err
	}
	return out, u.Save(nil)
}

// The UUID identifies the invitation; the password stays in a POST body.
func (s *Service) ContestInvitationPreview(ctx context.Context, id uuid.UUID) (map[string]any, error) {
	if s.db == nil {
		return nil, ErrContestInvitation
	}
	var name, format string
	var start, end time.Time
	var contest uuid.UUID
	err := s.db.QueryRowContext(ctx, `SELECT c.id,c.data->>'name',c.data->>'format',(c.data->>'startsAt')::timestamptz,(c.data->>'endsAt')::timestamptz FROM domain.contest_invitations i JOIN domain.contest_invitation_revisions r ON r.id=i.current_revision_id JOIN domain.contests c ON c.id=i.contest_id WHERE i.id=$1 AND NOT r.disabled AND (r.expires_at IS NULL OR r.expires_at>now()) AND c.deleted_at IS NULL AND COALESCE(c.data->>'deletedAt','')=''`, id).Scan(&contest, &name, &format, &start, &end)
	if err != nil {
		return nil, ErrContestInvitation
	}
	return map[string]any{"id": id, "contestId": contest, "name": name, "format": format, "startsAt": start, "endsAt": end}, nil
}
func (s *Service) AcceptContestInvitation(ctx context.Context, actor, invitation uuid.UUID, password string) (uuid.UUID, error) {
	if s.db == nil || !s.identities.IsActiveUser(actor) {
		return uuid.Nil, ErrForbidden
	}
	if len(password) < 1 || len(password) > 72 {
		return uuid.Nil, ErrInvitationPassword
	}
	var failures int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM domain.contest_invitation_attempts WHERE invitation_id=$1 AND user_id=$2 AND NOT successful AND occurred_at>now()-interval '5 minutes'`, invitation, actor).Scan(&failures); err != nil {
		return uuid.Nil, err
	}
	if failures >= 10 {
		return uuid.Nil, ErrInvitationRate
	}
	var hash string
	var contest, version uuid.UUID
	err := s.db.QueryRowContext(ctx, `SELECT i.contest_id,i.current_revision_id,r.password_hash FROM domain.contest_invitations i JOIN domain.contest_invitation_revisions r ON r.id=i.current_revision_id JOIN domain.contests c ON c.id=i.contest_id WHERE i.id=$1 AND NOT r.disabled AND (r.expires_at IS NULL OR r.expires_at>now()) AND c.deleted_at IS NULL AND COALESCE(c.data->>'deletedAt','')=''`, invitation).Scan(&contest, &version, &hash)
	if err != nil {
		return uuid.Nil, ErrContestInvitation
	}
	valid := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
	if _, err = s.db.ExecContext(ctx, `INSERT INTO domain.contest_invitation_attempts(id,invitation_id,user_id,successful) VALUES($1,$2,$3,$4)`, uuid.New(), invitation, actor, valid); err != nil {
		return uuid.Nil, err
	}
	if !valid {
		return uuid.Nil, ErrInvitationPassword
	}
	u, err := store.BeginUnit(s.db, ctx, true, actor, "ContestInvitationAccept", "join password invitation")
	if err != nil {
		return uuid.Nil, err
	}
	defer u.Tx.Rollback()
	var current uuid.UUID
	err = u.Tx.QueryRowContext(ctx, `SELECT i.current_revision_id FROM domain.contest_invitations i JOIN domain.contest_invitation_revisions r ON r.id=i.current_revision_id WHERE i.id=$1 AND NOT r.disabled AND (r.expires_at IS NULL OR r.expires_at>now())`, invitation).Scan(&current)
	if err != nil || current != version {
		return uuid.Nil, ErrContestInvitation
	}
	// Explicit deny always takes precedence over an invitation grant.
	next := NewService(transactionIdentities{tx: u.Tx})
	var raw []byte
	if err = u.Tx.QueryRowContext(ctx, `SELECT data FROM domain.contests WHERE id=$1 AND deleted_at IS NULL`, contest.String()).Scan(&raw); err != nil {
		return uuid.Nil, ErrContestNotFound
	}
	var c Contest
	if err = json.Unmarshal(raw, &c); err != nil {
		return uuid.Nil, err
	}
	next.contests[c.ID] = &c
	if err = s.loadContestACL(u.Tx, next, actor); err != nil {
		return uuid.Nil, err
	}
	if c.DeletedAt != nil || !next.identities.IsActiveUser(actor) || next.contestDecisionLocked(&c, actor).Denied {
		return uuid.Nil, ErrForbidden
	}
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO domain.contest_invitation_acceptances(id,invitation_id,user_id,accepted_at) VALUES($1,$2,$3,now()) ON CONFLICT(invitation_id,user_id) DO NOTHING`, uuid.New(), invitation, actor); err != nil {
		return uuid.Nil, err
	}
	if err = contestAccessAudit(ctx, u.Tx, actor, contest, "ContestInvitationAccept", "join password invitation", map[string]any{"invitationId": invitation}); err != nil {
		return uuid.Nil, err
	}
	var registered bool
	err = u.Tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM domain.participants WHERE parent_id=$1 AND id=$2 AND deleted_at IS NULL)`, contest.String(), actor.String()).Scan(&registered)
	if err != nil {
		return uuid.Nil, err
	}
	var rows []store.Row
	if !registered {
		rows = []store.Row{store.NewRow("domain.participants", contest.String(), actor.String(), true)}
	}
	return contest, u.Save(rows)
}

type ContestInvitationRevision struct {
	ID        uuid.UUID  `json:"id"`
	Revision  int        `json:"revision"`
	Disabled  bool       `json:"disabled"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	ChangedBy uuid.UUID  `json:"changedBy"`
	Reason    string     `json:"reason"`
	CreatedAt time.Time  `json:"createdAt"`
}

func (s *Service) ContestInvitationHistory(ctx context.Context, actor, id, invitation uuid.UUID, page int) ([]ContestInvitationRevision, int, error) {
	if s.db == nil {
		return nil, 0, ErrContestInvitation
	}
	access, err := s.ContestAccess(actor, id, time.Now())
	if err != nil || !access.AssignPermissions {
		return nil, 0, ErrForbidden
	}
	var total int
	if err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM domain.contest_invitation_revisions r JOIN domain.contest_invitations i ON i.id=r.invitation_id WHERE i.id=$1 AND i.contest_id=$2`, invitation, id.String()).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return nil, 0, ErrContestInvitation
	}
	rows, err := s.db.QueryContext(ctx, `SELECT r.id,r.revision_no,r.disabled,r.expires_at,r.changed_by,r.reason,r.created_at FROM domain.contest_invitation_revisions r JOIN domain.contest_invitations i ON i.id=r.invitation_id WHERE i.id=$1 AND i.contest_id=$2 ORDER BY r.revision_no DESC LIMIT 20 OFFSET $3`, invitation, id.String(), (max(1, page)-1)*20)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := []ContestInvitationRevision{}
	for rows.Next() {
		var v ContestInvitationRevision
		if err = rows.Scan(&v.ID, &v.Revision, &v.Disabled, &v.ExpiresAt, &v.ChangedBy, &v.Reason, &v.CreatedAt); err != nil {
			return nil, 0, err
		}
		items = append(items, v)
	}
	return items, total, rows.Err()
}
func (s *Service) RestoreContestInvitation(ctx context.Context, actor, id, invitation, revision uuid.UUID, expected int, reason string) (ContestInvitation, error) {
	if s.db == nil || strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return ContestInvitation{}, ErrInvalidInput
	}
	u, err := store.BeginUnit(s.db, ctx, true, actor, "ContestInvitationRestore", reason)
	if err != nil {
		return ContestInvitation{}, err
	}
	defer u.Tx.Rollback()
	if !contestAccessAdmin(ctx, u.Tx, actor, id) {
		return ContestInvitation{}, ErrForbidden
	}
	out := ContestInvitation{ID: invitation, ContestID: id}
	if err = u.Tx.QueryRowContext(ctx, `SELECT r.revision_no,i.created_by,i.created_at FROM domain.contest_invitations i JOIN domain.contest_invitation_revisions r ON r.id=i.current_revision_id WHERE i.id=$1 AND i.contest_id=$2`, invitation, id.String()).Scan(&out.Revision, &out.CreatedBy, &out.CreatedAt); err != nil {
		return out, ErrContestInvitation
	}
	if expected != out.Revision {
		return out, ErrContestACLConflict
	}
	var hash string
	if err = u.Tx.QueryRowContext(ctx, `SELECT password_hash,disabled,expires_at FROM domain.contest_invitation_revisions WHERE invitation_id=$1 AND id=$2`, invitation, revision).Scan(&hash, &out.Disabled, &out.ExpiresAt); err != nil {
		return out, ErrContestInvitation
	}
	out.Revision++
	head := uuid.New()
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO domain.contest_invitation_revisions(id,invitation_id,revision_no,password_hash,disabled,expires_at,changed_by,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,now())`, head, invitation, out.Revision, hash, out.Disabled, out.ExpiresAt, actor, reason); err != nil {
		return out, err
	}
	if _, err = u.Tx.ExecContext(ctx, `UPDATE domain.contest_invitations SET current_revision_id=$2 WHERE id=$1`, invitation, head); err != nil {
		return out, err
	}
	if err = contestAccessAudit(ctx, u.Tx, actor, id, "ContestInvitationRestore", reason, map[string]any{"invitationId": invitation, "restoredFrom": revision, "revision": out.Revision}); err != nil {
		return out, err
	}
	return out, u.Save(nil)
}
