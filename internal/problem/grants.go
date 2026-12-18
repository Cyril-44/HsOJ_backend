package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

type GrantSubject struct {
	Kind SubjectKind `json:"kind"`
	ID   uuid.UUID   `json:"-"`
}

func (s GrantSubject) MarshalJSON() ([]byte, error) {
	type view struct {
		Kind SubjectKind `json:"kind"`
		ID   *uuid.UUID  `json:"id,omitempty"`
	}
	var id *uuid.UUID
	if s.Kind != SubjectSitewide {
		value := s.ID
		id = &value
	}
	return json.Marshal(view{Kind: s.Kind, ID: id})
}

func (s *GrantSubject) UnmarshalJSON(data []byte) error {
	var value struct {
		Kind SubjectKind `json:"kind"`
		ID   *uuid.UUID  `json:"id"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	s.Kind = value.Kind
	s.ID = uuid.Nil
	if value.ID != nil {
		s.ID = *value.ID
	}
	return nil
}

// BatchGrantInput changes selected permissions or revokes selected entries
// atomically; unrelated subjects, roles and permissions remain unchanged.
type BatchGrantInput struct {
	ExpectedRevision int              `json:"expectedRevision"`
	TeamRoles        []teamModel.Role `json:"teamRoles,omitempty"`
	RevokeIDs        []uuid.UUID      `json:"revokeIds,omitempty"`
	Subjects         []GrantSubject   `json:"subjects"`
	Permissions      []Permission     `json:"permissions"`
	Effect           string           `json:"effect"`
	ExpiresAt        *time.Time       `json:"expiresAt,omitempty"`
	Reason           string           `json:"reason"`
}

type ACLRevision struct {
	CurrentOwnerID           *uuid.UUID `json:"currentOwnerId,omitempty"`
	PreviousOwnerID          *uuid.UUID `json:"previousOwnerId,omitempty"`
	NewOwnerID               *uuid.UUID `json:"newOwnerId,omitempty"`
	ID                       uuid.UUID  `json:"id"`
	RevisionNo               int        `json:"revision"`
	Items                    []Grant    `json:"items"`
	ChangedBy                uuid.UUID  `json:"changedBy"`
	Reason                   string     `json:"reason"`
	CreatedAt                time.Time  `json:"createdAt"`
	TestdataDownloadsEnabled bool       `json:"testdataDownloadsEnabled"`
}

func cloneGrants(in []Grant) []Grant {
	out := append([]Grant{}, in...)
	for i := range out {
		out[i].TeamRoles = append([]teamModel.Role{}, out[i].TeamRoles...)
		if out[i].ExpiresAt != nil {
			v := *out[i].ExpiresAt
			out[i].ExpiresAt = &v
		}
	}
	return out
}

func (p *storedProblem) aclVersion() int {
	if len(p.aclHistory) == 0 {
		return 0
	}
	return p.aclHistory[len(p.aclHistory)-1].RevisionNo
}
func (p *storedProblem) appendACL(actor uuid.UUID, reason string) {
	p.aclHistory = append(p.aclHistory, ACLRevision{ID: uuid.New(), RevisionNo: p.aclVersion() + 1, Items: cloneGrants(p.grants), ChangedBy: actor, Reason: reason, CreatedAt: time.Now().UTC(), TestdataDownloadsEnabled: p.testdataDownloadsEnabled})
}

func (s *Service) SetTestdataDownloadsEnabled(actor uuid.UUID, slug string, expected int, enabled bool, reason string) (ACLRevision, error) {
	if s.db != nil {
		var out ACLRevision
		err := s.runDatabase(slug, actor, true, "SetTestdataDownloadsEnabled", reason, func(rows *Service) error {
			var err error
			out, err = rows.SetTestdataDownloadsEnabled(actor, slug, expected, enabled, reason)
			return err
		})
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionManage) {
		return ACLRevision{}, ErrNotFound
	}
	if p.aclVersion() != expected {
		return ACLRevision{}, ErrRevisionConflict
	}
	if strings.TrimSpace(reason) == "" || !validRevisionReason(reason) {
		return ACLRevision{}, ErrInvalidInput
	}
	if p.testdataDownloadsEnabled == enabled {
		if len(p.aclHistory) > 0 {
			return p.aclHistory[len(p.aclHistory)-1], nil
		}
		return ACLRevision{Items: []Grant{}, TestdataDownloadsEnabled: enabled}, nil
	}
	p.testdataDownloadsEnabled = enabled
	p.appendACL(actor, reason)
	return p.aclHistory[len(p.aclHistory)-1], nil
}

func (s *Service) BatchGrants(actor uuid.UUID, slug string, input BatchGrantInput) ([]Grant, error) {
	if s.db != nil {
		var result []Grant
		err := s.runDatabase(slug, actor, true, "BatchGrants", input.Reason, func(rows *Service) error {
			var err error
			result, err = rows.BatchGrants(actor, slug, input)
			return err
		})
		return result, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionManage) {
		return nil, ErrNotFound
	}
	if strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		return nil, ErrInvalidInput
	}
	if input.ExpectedRevision != p.aclVersion() {
		return nil, ErrRevisionConflict
	}
	input.TeamRoles = append([]teamModel.Role{}, input.TeamRoles...)
	if !validTeamRoles(input.TeamRoles) {
		return nil, ErrInvalidInput
	}
	if len(input.RevokeIDs) > 0 {
		if len(input.RevokeIDs) > 200 || len(input.Subjects) > 0 || len(input.Permissions) > 0 || input.Effect != "" || input.ExpiresAt != nil {
			return nil, ErrInvalidInput
		}
		ids := make(map[uuid.UUID]bool, len(input.RevokeIDs))
		for _, id := range input.RevokeIDs {
			if id == uuid.Nil || ids[id] {
				return nil, ErrInvalidInput
			}
			ids[id] = true
		}
		found := 0
		next := make([]Grant, 0, len(p.grants))
		for _, grant := range p.grants {
			if ids[grant.ID] {
				found++
			} else {
				next = append(next, grant)
			}
		}
		if found != len(ids) {
			return nil, ErrInvalidInput
		}
		p.grants = next
		p.appendACL(actor, input.Reason)
		return append([]Grant{}, next...), nil
	}
	if len(input.Subjects) == 0 || len(input.Subjects) > 100 || len(input.Permissions) == 0 || len(input.Permissions) > 2 ||
		(input.Effect != "allow" && input.Effect != "deny") ||
		(input.ExpiresAt != nil && !input.ExpiresAt.After(time.Now().UTC())) {
		return nil, ErrInvalidInput
	}
	slices.Sort(input.TeamRoles)
	subjects := make(map[string]bool, len(input.Subjects))
	for _, subject := range input.Subjects {
		key := subjectKey(subject)
		if !validSubject(subject.Kind) || subject.Kind == SubjectUser && subject.ID == uuid.Nil || subject.Kind == SubjectTeam && subject.ID == uuid.Nil || subject.Kind == SubjectSitewide && subject.ID != uuid.Nil || subject.Kind != SubjectTeam && len(input.TeamRoles) > 0 || subjects[key] {
			return nil, ErrInvalidInput
		}
		subjects[key] = true
	}
	permissions := make(map[Permission]bool, len(input.Permissions))
	for _, permission := range input.Permissions {
		if !validPermission(permission) || permissions[permission] {
			return nil, ErrInvalidInput
		}
		permissions[permission] = true
	}
	// Validate the entire request before changing any rows.
	next := make([]Grant, 0, len(p.grants)+len(subjects)*len(permissions))
	for _, grant := range p.grants {
		if subjects[subjectKey(grantSubject(grant))] && permissions[grant.Permission] && (grant.Subject != SubjectTeam || slices.Equal(grant.TeamRoles, input.TeamRoles)) {
			continue
		}
		next = append(next, grant)
	}
	{
		for _, subject := range input.Subjects {
			for _, permission := range input.Permissions {
				next = append(next, Grant{ID: uuid.New(), ProblemID: p.ID, Subject: subject.Kind, SubjectID: subject.ID,
					TeamRoles:  rolesForSubject(subject.Kind, input.TeamRoles),
					Permission: permission, Effect: Effect(input.Effect), ExpiresAt: input.ExpiresAt,
					CreatedBy: actor, CreatedAt: time.Now().UTC()})
			}
		}
	}
	p.grants = next
	p.appendACL(actor, input.Reason)
	return append([]Grant{}, next...), nil
}

func (s *Service) ACL(actor uuid.UUID, slug string) (ACLRevision, error) {
	if s.db != nil {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return ACLRevision{}, err
		}
		defer tx.Rollback()
		if !s.CanInTransaction(tx, actor, slug, PermissionManage) {
			return ACLRevision{}, ErrNotFound
		}
		var id, problemID, ownerID uuid.UUID
		if err := tx.QueryRow(`SELECT id,owner_id,COALESCE(acl_revision_id,'`+zeroID+`') FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL`, slug).Scan(&problemID, &ownerID, &id); err != nil {
			return ACLRevision{}, err
		}
		if id == uuid.Nil {
			return ACLRevision{Items: []Grant{}, CurrentOwnerID: &ownerID}, nil
		}
		out, err := readACL(tx, problemID, id)
		if err != nil {
			return out, err
		}
		out.CurrentOwnerID = &ownerID
		return out, tx.Commit()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionManage) {
		return ACLRevision{}, ErrNotFound
	}
	ownerID := p.OwnerID
	if len(p.aclHistory) == 0 {
		return ACLRevision{Items: []Grant{}, CurrentOwnerID: &ownerID}, nil
	}
	out := p.aclHistory[len(p.aclHistory)-1]
	out.CurrentOwnerID = &ownerID
	out.Items = cloneGrants(out.Items)
	return out, nil
}
func (s *Service) ACLHistory(actor uuid.UUID, slug string, page, size int) ([]ACLRevision, int, error) {
	if !s.Can(actor, slug, PermissionManage) {
		return nil, 0, ErrNotFound
	}
	if s.db != nil {
		var total int
		if err := s.db.QueryRow(`SELECT count(*) FROM problem.acl_revisions a JOIN problem.problems p ON p.id=a.problem_id WHERE p.slug=$1`, slug).Scan(&total); err != nil {
			return nil, 0, err
		}
		rows, err := s.db.Query(`SELECT `+aclColumns+` FROM problem.acl_revisions a JOIN problem.problems p ON p.id=a.problem_id WHERE p.slug=$1 ORDER BY a.revision_no DESC LIMIT $2 OFFSET $3`, slug, size, (page-1)*size)
		if err != nil {
			return nil, 0, err
		}
		defer rows.Close()
		out := []ACLRevision{}
		for rows.Next() {
			var a ACLRevision
			if err := a.scan(rows); err != nil {
				return nil, 0, err
			}
			out = append(out, a)
		}
		return out, total, rows.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	all := append([]ACLRevision{}, p.aclHistory...)
	slices.Reverse(all)
	total := len(all)
	start := min((page-1)*size, total)
	for i := range all {
		all[i].Items = nil
	}
	return all[start:min(start+size, total)], total, nil
}
func (s *Service) RestoreACL(actor uuid.UUID, slug string, id uuid.UUID, expected int, reason string) (ACLRevision, error) {
	if s.db != nil {
		var out ACLRevision
		err := s.runDatabase(slug, actor, true, "RestoreACL", reason, func(next *Service) error {
			var err error
			out, err = next.RestoreACL(actor, slug, id, expected, reason)
			return err
		})
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionManage) {
		return ACLRevision{}, ErrNotFound
	}
	if p.aclVersion() != expected {
		return ACLRevision{}, ErrRevisionConflict
	}
	if strings.TrimSpace(reason) == "" || !validRevisionReason(reason) {
		return ACLRevision{}, ErrInvalidInput
	}
	var target ACLRevision
	found := false
	if s.transaction != nil {
		var err error
		target, err = readACL(s.transaction, p.ID, id)
		if err != nil {
			return target, err
		}
		found = true
	} else {
		for _, a := range p.aclHistory {
			if a.ID == id {
				target = a
				found = true
				break
			}
		}
	}
	if !found {
		return ACLRevision{}, ErrNotFound
	}
	p.grants = cloneGrants(target.Items)
	p.testdataDownloadsEnabled = target.TestdataDownloadsEnabled
	p.appendACL(actor, reason)
	return p.aclHistory[len(p.aclHistory)-1], nil
}

func rolesForSubject(kind SubjectKind, roles []teamModel.Role) []teamModel.Role {
	if kind != SubjectTeam {
		return nil
	}
	out := append([]teamModel.Role{}, roles...)
	slices.Sort(out)
	return out
}

func grantSubject(g Grant) GrantSubject { return GrantSubject{Kind: g.Subject, ID: g.SubjectID} }
func subjectKey(s GrantSubject) string {
	if s.Kind == SubjectSitewide {
		return string(s.Kind)
	}
	return string(s.Kind) + ":" + s.ID.String()
}

func (s *Service) ACLHistoryDetail(actor uuid.UUID, slug string, id uuid.UUID) (ACLRevision, error) {
	if !s.Can(actor, slug, PermissionManage) {
		return ACLRevision{}, ErrNotFound
	}
	if s.db != nil {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return ACLRevision{}, err
		}
		defer tx.Rollback()
		var problemID uuid.UUID
		if err := tx.QueryRow(`SELECT id FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL`, slug).Scan(&problemID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ACLRevision{}, ErrNotFound
			}
			return ACLRevision{}, err
		}
		out, err := readACL(tx, problemID, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ACLRevision{}, ErrNotFound
		}
		if err != nil {
			return out, err
		}
		return out, tx.Commit()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, entry := range s.problemBySlugLocked(slug).aclHistory {
		if entry.ID == id {
			entry.Items = cloneGrants(entry.Items)
			return entry, nil
		}
	}
	return ACLRevision{}, ErrNotFound
}
