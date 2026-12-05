package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrContestACLConflict = errors.New("contest authorization revision changed")

type ContestGrant struct {
	ID          uuid.UUID  `json:"id"`
	ContestID   uuid.UUID  `json:"contestId"`
	SubjectKind string     `json:"subjectKind"`
	SubjectID   uuid.UUID  `json:"subjectId,omitempty"`
	TeamRoles   []Role     `json:"teamRoles,omitempty"`
	Permission  string     `json:"permission"`
	Effect      string     `json:"effect"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	CreatedBy   uuid.UUID  `json:"createdBy"`
	CreatedAt   time.Time  `json:"createdAt"`
}
type ContestACLRevision struct {
	ID        uuid.UUID      `json:"id"`
	ContestID uuid.UUID      `json:"contestId"`
	Revision  int            `json:"revision"`
	Items     []ContestGrant `json:"items"`
	ChangedBy uuid.UUID      `json:"changedBy"`
	Reason    string         `json:"reason"`
	CreatedAt time.Time      `json:"createdAt"`
}
type ContestGrantSubject struct {
	Kind string    `json:"kind"`
	ID   uuid.UUID `json:"id,omitempty"`
}
type ContestACLChange struct {
	ExpectedRevision int                   `json:"expectedRevision"`
	Subjects         []ContestGrantSubject `json:"subjects"`
	TeamRoles        []Role                `json:"teamRoles,omitempty"`
	Permissions      []string              `json:"permissions"`
	Effect           string                `json:"effect"`
	RevokeIDs        []uuid.UUID           `json:"revokeIds,omitempty"`
	ExpiresAt        *time.Time            `json:"expiresAt,omitempty"`
	Reason           string                `json:"reason"`
}

type contestDecision struct {
	View, Edit, Assign, Denied bool
	BatchTest, BatchTestDenied bool
}

func (s *Service) contestDecisionLocked(c *Contest, actor uuid.UUID) contestDecision {
	return s.contestDecisionAtLocked(c, actor, time.Now().UTC())
}

func (s *Service) contestDecisionAtLocked(c *Contest, actor uuid.UUID, now time.Time) contestDecision {
	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) || c.DeletedAt != nil {
		return contestDecision{}
	}
	if c.CreatedBy == actor || s.identities.IsAdmin(actor) || s.contestSiteManagerLocked(actor) {
		return contestDecision{View: true, Edit: true, Assign: true, BatchTest: true}
	}
	view, edit, denyView, denyEdit := false, false, false, false
	batchTest, denyBatchTest := false, false
	for _, g := range s.contestACLItems(c.ID) {
		if g.ExpiresAt != nil && !g.ExpiresAt.After(now) {
			continue
		}
		match := g.SubjectKind == "user" && g.SubjectID == actor
		if g.SubjectKind == "team" {
			role, member := s.members[g.SubjectID][actor]
			if !member {
				role, member = s.contestRoleFacts[g.SubjectID][actor]
			}
			_, banned := s.blacklists[g.SubjectID][actor]
			match = member && !banned && (len(g.TeamRoles) == 0 || slices.Contains(g.TeamRoles, role))
		} else if g.SubjectKind == "sitewide" {
			match = true
		}
		if !match {
			continue
		}
		if g.Permission == "view" {
			if g.Effect == "deny" {
				denyView = true
			} else {
				view = true
			}
		}
		if g.Permission == "edit" {
			if g.Effect == "deny" {
				denyEdit = true
			} else {
				edit = true
			}
		}
		if g.Permission == "batch_test" {
			if g.Effect == "deny" {
				denyBatchTest = true
			} else {
				batchTest = true
			}
		}
	}
	return contestDecision{
		View: !denyView && (view || edit && !denyEdit || s.contestInvitees[c.ID][actor]),
		Edit: !denyView && !denyEdit && edit, Denied: denyView,
		BatchTest: batchTest && !denyBatchTest, BatchTestDenied: denyBatchTest,
	}
}

// contestSiteManagerLocked mirrors the site resource grant while the service
// lock is already held by contestDecisionLocked. The site-wide grant only
// confers management of contests; it never grants unrelated platform rights.
func (s *Service) contestSiteManagerLocked(actor uuid.UUID) bool {
	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
		return false
	}
	if s.identities.IsAdmin(actor) {
		return true
	}
	roles, ok := s.identities.(interface{ Role(uuid.UUID) string })
	if !ok || roles.Role(actor) != "moderator" {
		return false
	}
	override := effectiveSiteOverride(s.siteOverrides[actor], s.globalOverrides[actor])
	return override.Allow&PermContestManageAll != 0 && override.Deny&PermContestManageAll == 0
}
func (s *Service) contestACLItems(id uuid.UUID) []ContestGrant {
	history := s.contestACLs[id]
	if len(history) == 0 {
		return nil
	}
	return history[len(history)-1].Items
}
func (s *Service) contestSitewideLocked(id uuid.UUID) bool {
	for _, g := range s.contestACLItems(id) {
		if g.SubjectKind == "sitewide" && g.Permission == "view" && g.Effect == "deny" && (g.ExpiresAt == nil || g.ExpiresAt.After(time.Now().UTC())) {
			return false
		}
	}
	for _, g := range s.contestACLItems(id) {
		if g.SubjectKind == "sitewide" && g.Effect == "allow" && (g.Permission == "view" || g.Permission == "edit") && (g.ExpiresAt == nil || g.ExpiresAt.After(time.Now().UTC())) {
			return true
		}
	}
	return false
}
func (s *Service) appendContestACL(c *Contest, actor uuid.UUID, reason string, items []ContestGrant) ContestACLRevision {
	history := s.contestACLs[c.ID]
	version := 0
	if len(history) > 0 {
		version = history[len(history)-1].Revision
	}
	rev := ContestACLRevision{ID: uuid.New(), ContestID: c.ID, Revision: version + 1, Items: append([]ContestGrant{}, items...), ChangedBy: actor, Reason: reason, CreatedAt: time.Now().UTC()}
	s.contestACLs[c.ID] = append(history, rev)
	c.ACLRevisionID = rev.ID
	s.pendingContestACL = append(s.pendingContestACL, rev)
	return rev
}
func (s *Service) BatchContestGrants(actor, id uuid.UUID, input ContestACLChange) (ContestACLRevision, error) {
	if s.db != nil {
		if len(input.Subjects) > 100 {
			return ContestACLRevision{}, ErrInvalidInput
		}
		if err := s.validateContestSubjects(input.Subjects); err != nil {
			return ContestACLRevision{}, err
		}
		var out ContestACLRevision
		err := s.runDatabase(id.String(), actor, true, "ContestACL", input.Reason, func(rows *Service) error {
			var err error
			out, err = rows.BatchContestGrants(actor, id, input)
			return err
		})
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.contests[id]
	if c == nil || !s.contestDecisionLocked(c, actor).Assign {
		return ContestACLRevision{}, ErrForbidden
	}
	history := s.contestACLs[id]
	version := 0
	if len(history) > 0 {
		version = history[len(history)-1].Revision
	}
	if version != input.ExpectedRevision {
		return ContestACLRevision{}, ErrContestACLConflict
	}
	if strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		return ContestACLRevision{}, ErrInvalidInput
	}
	old := s.contestACLItems(id)
	items := make([]ContestGrant, 0, len(old)+len(input.Subjects)*len(input.Permissions))
	if len(input.RevokeIDs) > 0 {
		if len(input.RevokeIDs) > 200 || len(input.Subjects) > 0 || len(input.Permissions) > 0 {
			return ContestACLRevision{}, ErrInvalidInput
		}
		ids := map[uuid.UUID]bool{}
		for _, key := range input.RevokeIDs {
			if key == uuid.Nil || ids[key] {
				return ContestACLRevision{}, ErrInvalidInput
			}
			ids[key] = true
		}
		for _, g := range old {
			if ids[g.ID] {
				delete(ids, g.ID)
			} else {
				items = append(items, g)
			}
		}
		if len(ids) > 0 {
			return ContestACLRevision{}, ErrInvalidInput
		}
	} else {
		if len(input.Subjects) == 0 || len(input.Subjects) > 100 || len(input.Permissions) == 0 || len(input.Permissions) > 3 || (input.Effect != "allow" && input.Effect != "deny") || (input.ExpiresAt != nil && !input.ExpiresAt.After(time.Now().UTC())) {
			return ContestACLRevision{}, ErrInvalidInput
		}
		roles := append([]Role{}, input.TeamRoles...)
		slices.Sort(roles)
		for i, r := range roles {
			if r != RoleMember && r != RoleAdmin && r != RoleSuperAdmin && r != RoleOwner || i > 0 && r == roles[i-1] {
				return ContestACLRevision{}, ErrInvalidInput
			}
		}
		subjects := map[ContestGrantSubject]bool{}
		permissions := map[string]bool{}
		for _, sub := range input.Subjects {
			if (sub.Kind != "user" && sub.Kind != "team" && sub.Kind != "sitewide") || sub.Kind != "sitewide" && sub.ID == uuid.Nil || sub.Kind == "sitewide" && sub.ID != uuid.Nil || sub.Kind != "team" && len(roles) > 0 || subjects[sub] {
				return ContestACLRevision{}, ErrInvalidInput
			}
			if sub.Kind == "user" && !s.identities.IsActiveUser(sub.ID) {
				return ContestACLRevision{}, ErrInvalidInput
			}
			subjects[sub] = true
		}
		for _, p := range input.Permissions {
			if p != "view" && p != "edit" && p != "batch_test" || permissions[p] {
				return ContestACLRevision{}, ErrInvalidInput
			}
			permissions[p] = true
		}
		for _, g := range old {
			if subjects[ContestGrantSubject{g.SubjectKind, g.SubjectID}] && permissions[g.Permission] && (g.SubjectKind != "team" || slices.Equal(g.TeamRoles, roles)) {
				continue
			}
			items = append(items, g)
		}
		for _, sub := range input.Subjects {
			for _, p := range input.Permissions {
				r := roles
				if sub.Kind != "team" {
					r = nil
				}
				items = append(items, ContestGrant{ID: uuid.New(), ContestID: id, SubjectKind: sub.Kind, SubjectID: sub.ID, TeamRoles: r, Permission: p, Effect: input.Effect, ExpiresAt: input.ExpiresAt, CreatedBy: actor, CreatedAt: time.Now().UTC()})
			}
		}
	}
	return s.appendContestACL(c, actor, input.Reason, items), nil
}
func (s *Service) ContestACL(actor, id uuid.UUID) (ContestACLRevision, error) {
	if s.db != nil {
		var out ContestACLRevision
		err := s.runDatabase(id.String(), actor, false, "ContestACL", "", func(rows *Service) error { var err error; out, err = rows.ContestACL(actor, id); return err })
		return out, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.contests[id]
	if c == nil || !s.contestDecisionLocked(c, actor).Assign {
		return ContestACLRevision{}, ErrForbidden
	}
	h := s.contestACLs[id]
	if len(h) == 0 {
		return ContestACLRevision{Items: []ContestGrant{}}, nil
	}
	return h[len(h)-1], nil
}
func (s *Service) ContestACLHistory(actor, id uuid.UUID, page, size int) ([]ContestACLRevision, int, error) {
	if _, err := s.ContestACL(actor, id); err != nil {
		return nil, 0, err
	}
	page = max(1, page)
	size = max(1, min(100, size))
	if s.db == nil {
		h := s.contestACLs[id]
		out := []ContestACLRevision{}
		for i := len(h) - 1 - (page-1)*size; i >= 0 && len(out) < size; i-- {
			out = append(out, h[i])
		}
		return out, len(h), nil
	}
	var total int
	if err := s.db.QueryRow(`SELECT count(*) FROM contest.acl_revisions WHERE contest_id=$1`, id.String()).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT id,revision_no,created_by,reason,created_at FROM contest.acl_revisions WHERE contest_id=$1 ORDER BY revision_no DESC LIMIT $2 OFFSET $3`, id.String(), size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []ContestACLRevision{}
	for rows.Next() {
		var r ContestACLRevision
		r.ContestID = id
		r.Items = []ContestGrant{}
		if err := rows.Scan(&r.ID, &r.Revision, &r.ChangedBy, &r.Reason, &r.CreatedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}
func (s *Service) ContestACLDetail(actor, id, revision uuid.UUID) (ContestACLRevision, error) {
	if _, err := s.ContestACL(actor, id); err != nil {
		return ContestACLRevision{}, err
	}
	if s.db == nil {
		for _, r := range s.contestACLs[id] {
			if r.ID == revision {
				return r, nil
			}
		}
		return ContestACLRevision{}, ErrContestNotFound
	}
	r := ContestACLRevision{ID: revision, ContestID: id, Items: []ContestGrant{}}
	if err := s.db.QueryRow(`SELECT revision_no,created_by,reason,created_at FROM contest.acl_revisions WHERE id=$1 AND contest_id=$2`, revision, id.String()).Scan(&r.Revision, &r.ChangedBy, &r.Reason, &r.CreatedAt); err != nil {
		return r, ErrContestNotFound
	}
	items, err := readContestACLEntries(s.db, revision)
	for i := range items {
		items[i].ContestID = id
	}
	r.Items = items
	return r, err
}

// RestoreContestACL appends an ACL snapshot as a new authorization revision.
// Configuration and lifecycle fields are never read or changed here.
func (s *Service) RestoreContestACL(ctx context.Context, actor, id, revision uuid.UUID, expected int, reason string) (ContestACLRevision, error) {
	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return ContestACLRevision{}, ErrInvalidInput
	}
	if s.db != nil {
		target, err := s.ContestACLDetail(actor, id, revision)
		if err != nil {
			return ContestACLRevision{}, err
		}
		var out ContestACLRevision
		err = s.runDatabase(id.String(), actor, true, "ContestACLRestore", reason, func(rows *Service) error {
			c := rows.contests[id]
			if c == nil {
				return ErrContestNotFound
			}
			if !rows.contestDecisionLocked(c, actor).Assign {
				return ErrForbidden
			}
			history := rows.contestACLs[id]
			latest := 0
			if len(history) > 0 {
				latest = history[len(history)-1].Revision
			}
			if latest != expected {
				return ErrContestACLConflict
			}
			if len(history) > 0 && reflect.DeepEqual(history[len(history)-1].Items, target.Items) {
				out = history[len(history)-1]
				return nil
			}
			items := append([]ContestGrant(nil), target.Items...)
			for i := range items {
				items[i].ContestID = id
			}
			out = rows.appendContestACL(c, actor, reason, items)
			return nil
		})
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.contests[id]
	if c == nil || !s.contestDecisionLocked(c, actor).Assign {
		return ContestACLRevision{}, ErrForbidden
	}
	history := s.contestACLs[id]
	latest := 0
	if len(history) > 0 {
		latest = history[len(history)-1].Revision
	}
	if latest != expected {
		return ContestACLRevision{}, ErrContestACLConflict
	}
	var target *ContestACLRevision
	for i := range history {
		if history[i].ID == revision {
			target = &history[i]
			break
		}
	}
	if target == nil {
		return ContestACLRevision{}, ErrContestNotFound
	}
	if len(history) > 0 && reflect.DeepEqual(history[len(history)-1].Items, target.Items) {
		return history[len(history)-1], nil
	}
	items := append([]ContestGrant(nil), target.Items...)
	for i := range items {
		items[i].ContestID = id
	}
	return s.appendContestACL(c, actor, reason, items), nil
}

type contestQuery interface {
	Query(string, ...any) (*sql.Rows, error)
}

func readContestACLEntries(db contestQuery, id uuid.UUID) ([]ContestGrant, error) {
	rows, err := db.Query(`SELECT id,COALESCE(user_id,team_id::uuid,'00000000-0000-0000-0000-000000000000'::uuid),user_id IS NOT NULL,sitewide,to_json(team_roles),permission,effect,expires_at,created_by,created_at FROM contest.acl_entries WHERE revision_id=$1 ORDER BY created_at,id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ContestGrant{}
	for rows.Next() {
		var g ContestGrant
		var user, sitewide bool
		var roles []byte
		if err := rows.Scan(&g.ID, &g.SubjectID, &user, &sitewide, &roles, &g.Permission, &g.Effect, &g.ExpiresAt, &g.CreatedBy, &g.CreatedAt); err != nil {
			return nil, err
		}
		g.SubjectKind = "team"
		if user {
			g.SubjectKind = "user"
		} else if sitewide {
			g.SubjectKind = "sitewide"
			g.SubjectID = uuid.Nil
		}
		if err := json.Unmarshal(roles, &g.TeamRoles); err != nil {
			return nil, err
		}
		items = append(items, g)
	}
	return items, rows.Err()
}
func (s *Service) loadContestACL(tx *sql.Tx, next *Service, actor uuid.UUID) error {
	for id, c := range next.contests {
		if c.ACLRevisionID == uuid.Nil {
			continue
		}
		r := ContestACLRevision{ID: c.ACLRevisionID, ContestID: id, Items: []ContestGrant{}}
		if err := tx.QueryRow(`SELECT revision_no,created_by,reason,created_at FROM contest.acl_revisions WHERE id=$1 AND contest_id=$2`, r.ID, id.String()).Scan(&r.Revision, &r.ChangedBy, &r.Reason, &r.CreatedAt); err != nil {
			return err
		}
		items, err := readContestACLEntries(tx, r.ID)
		if err != nil {
			return err
		}
		for i := range items {
			items[i].ContestID = id
		}
		r.Items = items
		next.contestACLs[id] = []ContestACLRevision{r}
		for _, g := range items {
			if g.SubjectKind != "team" || g.SubjectID == uuid.Nil || next.members[g.SubjectID][actor] != "" {
				continue
			}
			var role Role
			err := tx.QueryRow(`SELECT data#>>'{}' FROM team.members WHERE parent_id=$1 AND id=$2 AND deleted_at IS NULL AND NOT EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=$1 AND b.id=$2 AND b.deleted_at IS NULL)`, g.SubjectID.String(), actor.String()).Scan(&role)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			if next.contestRoleFacts[g.SubjectID] == nil {
				next.contestRoleFacts[g.SubjectID] = map[uuid.UUID]Role{}
			}
			next.contestRoleFacts[g.SubjectID][actor] = role
		}
		var accepted bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM contest.invitations i JOIN contest.invitation_revisions r ON r.id=i.current_revision_id JOIN contest.invitation_acceptances a ON a.invitation_id=i.id WHERE i.contest_id=$1 AND a.user_id=$2 AND NOT r.disabled AND (r.expires_at IS NULL OR r.expires_at>now()))`, id.String(), actor).Scan(&accepted); err != nil {
			return err
		}
		if accepted {
			next.contestInvitees[id] = map[uuid.UUID]bool{actor: true}
		}
	}
	return nil
}
func (s *Service) saveContestACL(ctx context.Context, tx *sql.Tx) error {
	for _, r := range s.pendingContestACL {
		if _, err := tx.ExecContext(ctx, `INSERT INTO contest.acl_revisions(id,contest_id,revision_no,created_by,reason,created_at) VALUES($1,$2,$3,$4,$5,$6)`, r.ID, r.ContestID.String(), r.Revision, r.ChangedBy, r.Reason, r.CreatedAt); err != nil {
			return err
		}
		for _, g := range r.Items {
			var user, team any
			sitewide := false
			if g.SubjectKind == "user" {
				user = g.SubjectID
			} else if g.SubjectKind == "team" {
				team = g.SubjectID.String()
			} else if g.SubjectKind == "sitewide" {
				sitewide = true
			}
			roles, _ := json.Marshal(g.TeamRoles)
			if string(roles) == "null" {
				roles = []byte("[]")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO contest.acl_entries(revision_id,id,user_id,team_id,sitewide,team_roles,permission,effect,expires_at,created_by,created_at) VALUES($1,$2,$3,$4,$5,ARRAY(SELECT jsonb_array_elements_text($6::jsonb)),$7,$8,$9,$10,$11)`, r.ID, g.ID, user, team, sitewide, string(roles), g.Permission, g.Effect, g.ExpiresAt, g.CreatedBy, g.CreatedAt); err != nil {
				return err
			}
		}
	}
	return nil
}

// InitializeContestACL is used by the one-time maintenance conversion only.
func InitializeContestACL(ctx context.Context, tx *sql.Tx, c *Contest, actor uuid.UUID, items []ContestGrant, reason string) error {
	var maximum int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0) FROM contest.acl_revisions WHERE contest_id=$1`, c.ID.String()).Scan(&maximum); err != nil {
		return err
	}
	now := time.Now().UTC()
	revision := ContestACLRevision{ID: uuid.New(), ContestID: c.ID, Revision: maximum + 1, ChangedBy: actor, CreatedAt: now, Reason: reason, Items: items}
	for i := range revision.Items {
		revision.Items[i].ID = uuid.New()
		revision.Items[i].ContestID = c.ID
		revision.Items[i].CreatedBy = actor
		revision.Items[i].CreatedAt = now
	}
	c.ACLRevisionID = revision.ID
	s := &Service{pendingContestACL: []ContestACLRevision{revision}}
	return s.saveContestACL(ctx, tx)
}

func (s *Service) validateContestSubjects(subjects []ContestGrantSubject) error {
	if s.db == nil {
		return nil
	}
	for _, sub := range subjects {
		var exists bool
		var err error
		switch sub.Kind {
		case "user":
			err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM auth.users WHERE id=$1 AND is_active)`, sub.ID).Scan(&exists)
		case "team":
			err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM team.teams WHERE id=$1 AND deleted_at IS NULL)`, sub.ID.String()).Scan(&exists)
		case "sitewide":
			exists = sub.ID == uuid.Nil
		default:
			return ErrInvalidInput
		}
		if err != nil {
			return err
		}
		if !exists {
			return ErrInvalidInput
		}
	}
	return nil
}
