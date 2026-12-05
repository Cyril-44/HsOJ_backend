package judge

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

func (revision SubmissionRevision) MarshalJSON() ([]byte, error) {
	type plain SubmissionRevision
	raw, err := json.Marshal(plain(revision))
	if err != nil || revision.ResultVisibility != "compile_only" && revision.ResultVisibility != "aggregate" {
		return raw, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if revision.ResultVisibility == "compile_only" {
		for _, name := range []string{"verdict", "verdictCode", "score", "maxScore", "subtaskResults", "message", "totalTimeMs", "maxTimeMs", "peakMemoryKb", "cases", "progress", "finishedAt"} {
			delete(fields, name)
		}
	} else {
		for _, name := range []string{"cases", "progress", "message"} {
			delete(fields, name)
		}
	}
	return json.Marshal(fields)
}

// Contest inputs require a specific contest, never a global temporary grant.
type ContestInputStore interface {
	ContestInputs(actor, contestID uuid.UUID, slug string) (problem.ProblemDetail, problem.TestDataRevision, error)
}

type VirtualContestInputStore interface {
	VirtualContestInputs(actor, contestID, virtualID uuid.UUID, slug string) (problem.ProblemDetail, problem.TestDataRevision, error)
}

type contestResultPolicy interface {
	ContestSubmissionAccess(actor, contestID uuid.UUID, now time.Time) (manage, results, shared, caseFiles, caseDetails bool)
}

type virtualContestResultPolicy interface {
	VirtualContestSubmissionAccess(actor, contestID, virtualID uuid.UUID, now time.Time) (manage, results, shared, caseFiles, caseDetails bool)
}

func (s *Service) contestAccess(actor, contestID uuid.UUID) (manage, results, shared, caseFiles, caseDetails bool) {
	if policy, ok := s.contestVisibility.(contestResultPolicy); ok {
		return policy.ContestSubmissionAccess(actor, contestID, time.Now().UTC())
	}
	// A missing policy must never expose participant results or testcase files.
	admin := s.identities != nil && s.identities.IsAdmin(actor)
	return admin, admin, false, admin, admin
}

func (s *Service) submissionContestAccess(actor, contestID, virtualID uuid.UUID) (manage, results, shared, caseFiles, caseDetails bool) {
	if virtualID != uuid.Nil {
		if policy, ok := s.contestVisibility.(virtualContestResultPolicy); ok {
			return policy.VirtualContestSubmissionAccess(actor, contestID, virtualID, time.Now().UTC())
		}
		admin := s.identities != nil && s.identities.IsAdmin(actor)
		return admin, admin, false, admin, admin
	}
	return s.contestAccess(actor, contestID)
}

func (s *Service) projectContestView(actor uuid.UUID, view *SubmissionView) {
	if view.ContestID == uuid.Nil {
		return
	}
	manage, results, _, caseFiles, caseDetails := s.submissionContestAccess(actor, view.ContestID, view.VirtualParticipationID)
	view.CanRejudge = manage
	view.CaseFilesAvailable = caseFiles
	view.ResultVisibility = "full"
	if !results {
		view.ResultVisibility = "compile_only"
	} else if !caseDetails {
		view.ResultVisibility = "aggregate"
	}
	for i := range view.Revisions {
		r := &view.Revisions[i]
		r.ResultVisibility = view.ResultVisibility
		if !caseFiles {
			for j := range r.CaseResults {
				r.CaseResults[j].Artifacts = nil
				r.CaseResults[j].Message = ""
				r.CaseResults[j].CheckerMessage = ""
			}
		}
		if !caseDetails && results {
			r.CaseResults = nil
			if !view.SourceAvailable {
				r.CompileOutput = nil
				r.Message = ""
			}
			// While execution is still in flight, partial testcase results can
			// change totals and UpdatedAt on every SSE event. Keep the aggregate
			// view stable until the judgment reaches a terminal state.
			if r.Status != SubmissionStatusDone && r.Status != SubmissionStatusFailed {
				r.Score, r.MaxScore = 0, nil
				r.TotalTimeMS, r.MaxTimeMS, r.PeakMemoryKB = 0, 0, 0
				r.SubtaskResults = nil
				r.Verdict, r.VerdictCode = "submitted", "pending"
				r.FinishedAt = nil
			}
		}
		// Checker diagnostics may include actual test bytes. Compilation has
		// its own artifact and is the only diagnostic allowed in contest views.
		if !caseFiles {
			r.Message = ""
		}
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
	if results && !caseDetails {
		if view.CurrentRevision.Status != SubmissionStatusDone && view.CurrentRevision.Status != SubmissionStatusFailed {
			view.UpdatedAt = view.CreatedAt
		}
	}
}
