package domain

import "github.com/google/uuid"

// MemberRoles reads only current membership facts, never contests or content.
// Blacklisted members do not receive permissions through this domain.
func (s *Service) MemberRoles(user uuid.UUID) (map[uuid.UUID]Role, error) {
	out := map[uuid.UUID]Role{}
	if s.db != nil {
		rows, err := s.db.Query(`SELECT m.parent_id,m.data#>>'{}' FROM domain.members m
 JOIN domain.domains d ON d.parent_id='' AND d.id=m.parent_id AND d.deleted_at IS NULL
 WHERE m.id=$1 AND m.deleted_at IS NULL AND NOT EXISTS (
 SELECT 1 FROM domain.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL)`, user.String())
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var role Role
			if err := rows.Scan(&id, &role); err != nil {
				return nil, err
			}
			out[id] = role
		}
		return out, rows.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for id, members := range s.members {
		if _, banned := s.blacklists[id][user]; banned {
			continue
		}
		if role, ok := members[user]; ok {
			out[id] = role
		}
	}
	return out, nil
}
