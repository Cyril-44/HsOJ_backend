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
	if s.db != nil {
		var archived bool
		if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM judge.case_output_previews WHERE file_id=$1)`, fileID.String()).Scan(&archived); err != nil {
			return false, false, false, err
		}
		if archived {
			// Archived per-case outputs are preview-only even when their former
			// storage category was generic userdata.
			return true, false, false, nil
		}
	}
	submissionID, recognized, err := s.judgeArtifactSubmission(fileID)
	if err != nil || !recognized {
		return recognized, false, false, err
	}
	_, _, _, _, kind, scopeRecognized, scopeErr := s.ArtifactStorageScope(fileID)
	if scopeErr != nil {
		return true, false, false, scopeErr
	}
	if !scopeRecognized || kind != "compileOutput" {
		// Per-case results are permanently preview-only, including temporary
		// submissions and contest manager views. Compiler logs retain their ACL.
		return true, false, false, nil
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

// ArtifactStorageScope returns the historical storage owner and problem slug
// pinned to a judge-created artifact. Callers must still authorize the
// submission with ArtifactDownloadDecision before granting access.
func (s *Service) ArtifactStorageScope(fileID uuid.UUID) (owner, problemID uuid.UUID, slug string, contestID uuid.UUID, kind string, recognized bool, err error) {
	submissionID, recognized, err := s.judgeArtifactSubmission(fileID)
	if err != nil || !recognized {
		return uuid.Nil, uuid.Nil, "", uuid.Nil, "", recognized, err
	}
	if s.db != nil {
		err = s.db.QueryRow(`SELECT (s.data->'submission'->>'userId')::uuid,COALESCE(NULLIF(s.data->'submission'->>'problemId','')::uuid,'00000000-0000-0000-0000-000000000000'::uuid),COALESCE(p.slug,NULLIF(s.data->'submission'->>'problemSlug',''),''),COALESCE(NULLIF(s.data->'submission'->>'contestId','')::uuid,'00000000-0000-0000-0000-000000000000'::uuid),
CASE
 WHEN r.data->'revision'->'compileOutput'->>'fileId'=$2 THEN 'compileOutput'
 WHEN EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.data->'revision'->'cases')='array' THEN r.data->'revision'->'cases' ELSE '[]'::jsonb END) c WHERE c->'artifacts'->'output'->>'fileId'=$2) THEN 'output'
 WHEN EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.data->'revision'->'cases')='array' THEN r.data->'revision'->'cases' ELSE '[]'::jsonb END) c WHERE c->'artifacts'->'feed'->>'fileId'=$2) THEN 'feed'
 WHEN EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.data->'revision'->'cases')='array' THEN r.data->'revision'->'cases' ELSE '[]'::jsonb END) c WHERE c->'artifacts'->'stageAOutput'->>'fileId'=$2) THEN 'stageAOutput'
 WHEN EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.data->'revision'->'cases')='array' THEN r.data->'revision'->'cases' ELSE '[]'::jsonb END) c WHERE c->'artifacts'->'stderr'->>'fileId'=$2) THEN 'stderr'
 WHEN EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.data->'revision'->'cases')='array' THEN r.data->'revision'->'cases' ELSE '[]'::jsonb END) c WHERE c->'artifacts'->'checkerOutput'->>'fileId'=$2) THEN 'checkerOutput'
 ELSE '' END
FROM judge.submissions s LEFT JOIN problem.problems p ON p.id=NULLIF(s.data->'submission'->>'problemId','')::uuid LEFT JOIN judge.revisions r ON r.parent_id=s.id AND r.deleted_at IS NULL WHERE s.id=$1 AND s.deleted_at IS NULL AND (r.data->'revision'->'compileOutput'->>'fileId'=$2 OR EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.data->'revision'->'cases')='array' THEN r.data->'revision'->'cases' ELSE '[]'::jsonb END) c WHERE c->'artifacts' @> jsonb_build_object('output',jsonb_build_object('fileId',$2)) OR c->'artifacts' @> jsonb_build_object('feed',jsonb_build_object('fileId',$2)) OR c->'artifacts' @> jsonb_build_object('stageAOutput',jsonb_build_object('fileId',$2)) OR c->'artifacts' @> jsonb_build_object('stderr',jsonb_build_object('fileId',$2)) OR c->'artifacts' @> jsonb_build_object('checkerOutput',jsonb_build_object('fileId',$2)))) LIMIT 1`, submissionID.String(), fileID.String()).Scan(&owner, &problemID, &slug, &contestID, &kind)
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, uuid.Nil, "", uuid.Nil, "", true, ErrSubmissionNotFound
		}
		return owner, problemID, slug, contestID, kind, true, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored := s.items[submissionID]
	if stored == nil {
		return uuid.Nil, uuid.Nil, "", uuid.Nil, "", true, ErrSubmissionNotFound
	}
	kind = ""
	for _, revision := range stored.revisions {
		if revision.CompileOutput != nil && revision.CompileOutput.FileID == fileID {
			kind = "compileOutput"
		}
		for _, record := range revision.CaseResults {
			if record.Artifacts == nil {
				continue
			}
			for _, item := range []struct {
				kind     string
				artifact *Artifact
			}{{"output", record.Artifacts.Output}, {"feed", record.Artifacts.Feed}, {"stageAOutput", record.Artifacts.StageAOutput}, {"stderr", record.Artifacts.Stderr}, {"checkerOutput", record.Artifacts.CheckerOutput}} {
				if item.artifact != nil && item.artifact.FileID == fileID {
					kind = item.kind
				}
			}
		}
	}
	return stored.UserID, stored.ProblemID, stored.ProblemSlug, stored.ContestID, kind, true, nil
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
