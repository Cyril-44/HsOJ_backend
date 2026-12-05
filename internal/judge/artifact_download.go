package judge

import (
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// ArtifactDownloadDecision distinguishes judge-created objects from ordinary
// storage files. A false recognized result means callers must apply the
// ordinary storage authorization rules.
func (s *Service) ArtifactDownloadDecision(actor, fileID uuid.UUID) (recognized, allowed, bypassOwner bool, err error) {
	submissionID, recognized, err := s.judgeArtifactSubmission(fileID)
	if err != nil || !recognized {
		return recognized, false, false, err
	}
	view, err := s.View(actor, submissionID)
	if err != nil {
		return true, false, false, err
	}
	if view.ContestID == uuid.Nil {
		if !view.Temporary {
			for _, revision := range view.Revisions {
				if revision.CompileOutput != nil && revision.CompileOutput.FileID == fileID {
					return true, true, false, nil
				}
				for _, record := range revision.CaseResults {
					if record.Artifacts == nil {
						continue
					}
					for _, artifact := range []*Artifact{record.Artifacts.Output, record.Artifacts.StageAOutput, record.Artifacts.Stderr, record.Artifacts.Feed, record.Artifacts.CheckerOutput} {
						if artifact != nil && artifact.FileID == fileID {
							return true, true, false, nil
						}
					}
				}
			}
			return true, false, false, nil
		}
		return true, true, false, nil
	}
	manage, _, _, _, _ := s.submissionContestAccess(actor, view.ContestID, view.VirtualParticipationID)
	if manage {
		return true, true, true, nil
	}
	for _, revision := range view.Revisions {
		if revision.CompileOutput != nil && revision.CompileOutput.FileID == fileID {
			return true, true, false, nil
		}
	}
	return true, false, false, nil
}

// IsJudgeArtifact reports whether a UUID belongs to an immutable judge
// artifact, including objects that also have a normal storage record.
func (s *Service) IsJudgeArtifact(fileID uuid.UUID) (bool, error) {
	_, exists, err := s.judgeArtifactSubmission(fileID)
	return exists, err
}

func (s *Service) judgeArtifactSubmission(fileID uuid.UUID) (uuid.UUID, bool, error) {
	var query interface{ QueryRow(string, ...any) *sql.Row }
	if s.tx != nil {
		query = s.tx
	} else if s.db != nil {
		query = s.db
	}
	if query != nil {
		var parent string
		err := query.QueryRow(`SELECT parent_id FROM judge.artifacts WHERE id=$1 AND deleted_at IS NULL`, fileID.String()).Scan(&parent)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return uuid.Nil, false, nil
			}
			return uuid.Nil, false, err
		}
		submissionID, err := uuid.Parse(parent)
		if err != nil {
			return uuid.Nil, false, err
		}
		return submissionID, true, nil
	}
	s.mu.RLock()
	item, exists := s.artifacts[fileID]
	s.mu.RUnlock()
	return item.SubmissionID, exists, nil
}
