package judge

import "github.com/google/uuid"

// Snapshot/restore adapters for the judge service (submissions with their
// immutable revision chains and artifact registry).  The Redis-backed job
// queue and SSE subscribers are runtime-only and never checkpointed.

type submissionState struct {
	Submission    Submission           `json:"submission"`
	Source        string               `json:"source"`
	PartnerSource string               `json:"partnerSource,omitempty"`
	Revisions     []SubmissionRevision `json:"revisions"`
	Current       uuid.UUID            `json:"currentRevisionId"`
	Jobs          map[string]string    `json:"jobs"` // jobID -> submissionID
}

type judgeSnapshot struct {
	Submissions []submissionState `json:"submissions"`
	NextSubID   int64             `json:"nextSubId"`
	Artifacts   map[string]string `json:"artifacts"` // fileID -> content (fallback store)
}

func (s *Service) ExportState() any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snapshot := judgeSnapshot{
		NextSubID: s.nextSubID,
		Artifacts: map[string]string{},
	}
	for _, stored := range s.items {
		state := submissionState{
			Submission: stored.Submission, Source: stored.source, PartnerSource: stored.partnerSource,
			Revisions: append([]SubmissionRevision(nil), stored.revisions...),
			Current:   stored.CurrentRevisionID,
			Jobs:      map[string]string{},
		}
		for jobID, submissionID := range stored.jobs {
			state.Jobs[jobID.String()] = submissionID.String()
		}
		snapshot.Submissions = append(snapshot.Submissions, state)
	}
	for fileID, artifact := range s.artifacts {
		snapshot.Artifacts[fileID.String()] = artifact.Content
	}
	return snapshot
}

func (s *Service) ImportState(payload any) error {
	raw, ok := payload.(*judgeSnapshot)
	if !ok {
		return ErrInvalidSubmission
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = map[uuid.UUID]*StoredSubmission{}
	s.byJob = map[uuid.UUID]uuid.UUID{}
	for _, state := range raw.Submissions {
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
	}
	s.nextSubID = raw.NextSubID
	s.artifacts = map[uuid.UUID]storedArtifact{}
	for fileID, content := range raw.Artifacts {
		if id, err := uuid.Parse(fileID); err == nil {
			s.artifacts[id] = storedArtifact{Content: content, SubmissionID: uuid.Nil}
		}
	}
	s.idempotency = map[string]idempotencyRecord{}
	s.subscribers = map[uuid.UUID]map[int64]subscriber{}
	return nil
}
