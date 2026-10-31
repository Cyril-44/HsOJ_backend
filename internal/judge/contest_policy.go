package judge

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

func (revision SubmissionRevision) MarshalJSON() ([]byte, error) {
	type plain SubmissionRevision
	raw, err := json.Marshal(plain(revision))
	if err != nil || revision.ResultVisibility != "compile_only" {
		return raw, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, name := range []string{"verdict", "verdictCode", "score", "maxScore", "subtaskResults", "message", "totalTimeMs", "maxTimeMs", "peakMemoryKb", "cases", "progress", "finishedAt"} {
		delete(fields, name)
	}
	return json.Marshal(fields)
}

// Contest inputs require a specific contest, never a global temporary grant.
type ContestInputStore interface {
	ContestInputs(actor, contestID uuid.UUID, slug string) (problem.ProblemDetail, problem.TestDataRevision, error)
}

type contestResultPolicy interface {
	ContestSubmissionAccess(actor, contestID uuid.UUID, now time.Time) (manage, results, shared bool)
}

func (s *Service) contestAccess(actor, contestID uuid.UUID) (manage, results, shared bool) {
	if policy, ok := s.contestVisibility.(contestResultPolicy); ok {
		return policy.ContestSubmissionAccess(actor, contestID, time.Now().UTC())
	}
	// A missing policy must never expose participant results.
	admin := s.identities != nil && s.identities.IsAdmin(actor)
	return admin, admin, false
}

func (s *Service) projectContestView(actor uuid.UUID, view *SubmissionView) {
	if view.ContestID == uuid.Nil {
		return
	}
	manage, results, _ := s.contestAccess(actor, view.ContestID)
	view.CanRejudge = manage
	view.CaseFilesAvailable = false
	view.ResultVisibility = "full"
	if !results {
		view.ResultVisibility = "compile_only"
	}
	for i := range view.Revisions {
		r := &view.Revisions[i]
		r.ResultVisibility = view.ResultVisibility
		for j := range r.CaseResults {
			r.CaseResults[j].Artifacts = nil
			r.CaseResults[j].Message = ""
			r.CaseResults[j].CheckerMessage = ""
		}
		// Checker diagnostics may include actual test bytes. Compilation has
		// its own artifact and is the only diagnostic allowed in contest views.
		r.Message = ""
		if !results {
			compilationFailed := r.CompilationStatus == "failed"
			wasRunning := r.Status != SubmissionStatusQueued
			r.Status = SubmissionStatusQueued
			r.CompilationStatus = "pending"
			if r.Progress != nil || wasRunning {
				r.Status = SubmissionStatusRunning
				r.CompilationStatus = "compiling"
			}
			if r.CompilationFinishedAt != nil {
				r.Status, r.CompilationStatus = SubmissionStatusDone, "succeeded"
				if compilationFailed {
					r.Status, r.CompilationStatus = SubmissionStatusFailed, "failed"
				}
			}
			r.Verdict, r.VerdictCode = "submitted", "pending"
			r.Score, r.MaxScore, r.SubtaskResults = 0, nil, nil
			r.TotalTimeMS, r.MaxTimeMS, r.PeakMemoryKB = 0, 0, 0
			r.CaseResults, r.Progress, r.FinishedAt = nil, nil, nil
		}
		if r.ID == view.CurrentRevisionID {
			view.CurrentRevision = *r
		}
	}
	if !results {
		view.UpdatedAt = view.CurrentRevision.CreatedAt
		if view.CurrentRevision.CompilationFinishedAt != nil {
			view.UpdatedAt = *view.CurrentRevision.CompilationFinishedAt
		}
	}
}

// ArtifactDownloadAllowed closes the raw/batch download path for remembered
// testcase output UUIDs. Compilation artifacts remain downloadable.
func (s *Service) ArtifactDownloadAllowed(actor, fileID uuid.UUID) (bool, error) {
	var submissionID uuid.UUID
	if s.db != nil {
		var parent string
		err := s.db.QueryRow(`SELECT parent_id FROM judge.artifacts WHERE id=$1 AND deleted_at IS NULL`, fileID.String()).Scan(&parent)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return true, nil
			}
			return false, err
		}
		var errParse error
		submissionID, errParse = uuid.Parse(parent)
		if errParse != nil {
			return false, errParse
		}
	} else {
		s.mu.RLock()
		record, ok := s.artifacts[fileID]
		s.mu.RUnlock()
		if !ok {
			return true, nil
		}
		submissionID = record.SubmissionID
	}
	view, err := s.View(actor, submissionID)
	if err != nil {
		return false, err
	}
	if view.ContestID == uuid.Nil {
		return true, nil
	}
	for _, revision := range view.Revisions {
		if revision.CompileOutput != nil && revision.CompileOutput.FileID == fileID {
			return true, nil
		}
	}
	return false, nil
}
