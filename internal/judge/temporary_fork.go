package judge

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

type TemporaryForkSnapshot struct {
	OwnerID  uuid.UUID
	Language string
	Snapshot TemporarySnapshot
}

// Export only private execution data; never hydrate judgments, source or result
// artifacts merely to prepare another temporary test.
func (s *Service) TemporaryFork(actor, id uuid.UUID) (TemporaryForkSnapshot, error) {
	var submission Submission
	var snapshot *TemporarySnapshot
	if s.db != nil {
		var raw, temporary []byte
		err := s.db.QueryRow(`SELECT data->'submission',data->'temporary' FROM judge.submissions WHERE id=$1 AND deleted_at IS NULL`, id.String()).Scan(&raw, &temporary)
		if errors.Is(err, sql.ErrNoRows) {
			return TemporaryForkSnapshot{}, ErrSubmissionNotFound
		}
		if err != nil {
			return TemporaryForkSnapshot{}, err
		}
		if err = json.Unmarshal(raw, &submission); err != nil {
			return TemporaryForkSnapshot{}, err
		}
		if actor != submission.UserID && !s.identities.IsAdmin(actor) {
			return TemporaryForkSnapshot{}, ErrSubmissionForbidden
		}
		if !submission.Temporary {
			return TemporaryForkSnapshot{}, ErrInvalidSubmission
		}
		if err = json.Unmarshal(temporary, &snapshot); err != nil {
			return TemporaryForkSnapshot{}, err
		}
	} else {
		s.mu.RLock()
		defer s.mu.RUnlock()
		stored, ok := s.items[id]
		if !ok {
			return TemporaryForkSnapshot{}, ErrSubmissionNotFound
		}
		submission = stored.Submission
		raw, _ := json.Marshal(stored.temporary)
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			return TemporaryForkSnapshot{}, err
		}
	}
	if actor != submission.UserID && !s.identities.IsAdmin(actor) {
		return TemporaryForkSnapshot{}, ErrSubmissionForbidden
	}
	if !submission.Temporary || snapshot == nil {
		return TemporaryForkSnapshot{}, ErrInvalidSubmission
	}
	return TemporaryForkSnapshot{OwnerID: submission.UserID, Language: submission.Language, Snapshot: *snapshot}, nil
}
