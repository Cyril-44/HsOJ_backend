package storage

import (
	"github.com/google/uuid"
)

const MaxDeleteBatch = 10000

// NormalizeDeleteIDs bounds work and canonicalizes UUIDs before any mutation.
func NormalizeDeleteIDs(ids []string) ([]string, error) {
	if len(ids) == 0 || len(ids) > MaxDeleteBatch {
		return nil, ErrInvalid
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil {
			return nil, ErrInvalid
		}
		key := id.String()
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out, nil
}
