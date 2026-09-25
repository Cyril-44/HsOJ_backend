package judge

import (
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

// Entity-level persistence: one document per submission (its immutable
// revision chain, sources and job index) plus one document per artifact
// registry row.  Mutations mark the entities dirty under the service
// lock; the checkpoint flush exports only those.

// markDirty records an entity for the next flush.  Callers hold the lock.
func (s *Service) markDirty(kind, id string) {
	if s.dirtyEntities == nil {
		s.dirtyEntities = map[string]struct{}{}
	}
	s.dirtyEntities[kind+":"+id] = struct{}{}
}

// TakeDirtyEntities exports and clears the dirty set.
func (s *Service) TakeDirtyEntities() []store.EntityRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dirtyEntities) == 0 {
		return nil
	}
	records := make([]store.EntityRecord, 0, len(s.dirtyEntities))
	for key := range s.dirtyEntities {
		kind, id, _ := strings.Cut(key, ":")
		switch kind {
		case "submission":
			if stored := s.items[uuid.MustParse(id)]; stored != nil {
				state := submissionState{
					Submission: stored.Submission, Source: stored.source,
					PartnerSource: stored.partnerSource,
					Revisions:     append([]SubmissionRevision(nil), stored.revisions...),
					Current:       stored.CurrentRevisionID,
					Jobs:          map[string]string{},
				}
				for jobID, submissionID := range stored.jobs {
					state.Jobs[jobID.String()] = submissionID.String()
				}
				records = append(records, store.EntityRecord{Type: "submission", ID: id, Data: state})
			}
		case "artifact":
			if artifact, ok := s.artifacts[uuid.MustParse(id)]; ok {
				records = append(records, store.EntityRecord{Type: "artifact", ID: id, Data: artifact})
			}
		}
	}
	s.dirtyEntities = nil
	return records
}

// RequeueEntities re-marks records dirty after a failed flush so the next
// checkpoint retries them instead of silently dropping the update (the
// dirty set was already cleared by TakeDirtyEntities).
func (s *Service) RequeueEntities(records []store.EntityRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range records {
		s.markDirty(record.Type, record.ID)
	}
}

// RestoreEntity decodes one durable row.
func (s *Service) RestoreEntity(kind, id string, raw json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "submission":
		var state submissionState
		if err := json.Unmarshal(raw, &state); err != nil {
			return err
		}
		stored := &StoredSubmission{
			Submission: state.Submission, source: state.Source, partnerSource: state.PartnerSource,
			revisions: state.Revisions,
			jobs:      map[uuid.UUID]uuid.UUID{},
		}
		stored.CurrentRevisionID = state.Current
		for jobID, submissionID := range state.Jobs {
			job, err1 := uuid.Parse(jobID)
			submission, err2 := uuid.Parse(submissionID)
			if err1 == nil && err2 == nil {
				stored.jobs[job] = submission
				s.byJob[job] = submission
			}
		}
		s.items[state.Submission.ID] = stored
	case "artifact":
		var artifact storedArtifact
		if err := json.Unmarshal(raw, &artifact); err != nil {
			return err
		}
		fileID, err := uuid.Parse(id)
		if err != nil {
			return err
		}
		s.artifacts[fileID] = artifact
	}
	return nil
}

// RestoreFinalize rebuilds runtime-only state after all rows are loaded.
func (s *Service) RestoreFinalize() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idempotency = map[string]idempotencyRecord{}
	s.subscribers = map[uuid.UUID]map[int64]subscriber{}
	return nil
}
