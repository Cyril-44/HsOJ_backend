package problem

import (
	"strings"
	"time"

	"github.com/google/uuid"
)

type GrantSubject struct {
	Kind SubjectKind `json:"kind"`
	ID   uuid.UUID   `json:"id"`
}

// BatchGrantInput changes the selected permissions atomically. Inherit removes
// explicit overrides; unrelated subjects and permissions remain unchanged.
type BatchGrantInput struct {
	RevokeIDs   []uuid.UUID    `json:"revokeIds,omitempty"`
	Subjects    []GrantSubject `json:"subjects"`
	Permissions []Permission   `json:"permissions"`
	Effect      string         `json:"effect"`
	ExpiresAt   *time.Time     `json:"expiresAt,omitempty"`
	Reason      string         `json:"reason"`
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
		return append([]Grant{}, next...), nil
	}
	if len(input.Subjects) == 0 || len(input.Subjects) > 100 || len(input.Permissions) == 0 || len(input.Permissions) > 2 ||
		(input.Effect != "allow" && input.Effect != "deny" && input.Effect != "inherit") ||
		(input.ExpiresAt != nil && !input.ExpiresAt.After(time.Now().UTC())) {
		return nil, ErrInvalidInput
	}
	subjects := make(map[GrantSubject]bool, len(input.Subjects))
	for _, subject := range input.Subjects {
		if !validSubject(subject.Kind) || subject.ID == uuid.Nil || subjects[subject] {
			return nil, ErrInvalidInput
		}
		subjects[subject] = true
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
		if subjects[GrantSubject{grant.Subject, grant.SubjectID}] && permissions[grant.Permission] {
			continue
		}
		next = append(next, grant)
	}
	if input.Effect != "inherit" {
		for _, subject := range input.Subjects {
			for _, permission := range input.Permissions {
				next = append(next, Grant{ID: uuid.New(), ProblemID: p.ID, Subject: subject.Kind, SubjectID: subject.ID,
					Permission: permission, Effect: Effect(input.Effect), ExpiresAt: input.ExpiresAt,
					CreatedBy: actor, CreatedAt: time.Now().UTC()})
			}
		}
	}
	p.grants = next
	return append([]Grant{}, next...), nil
}
