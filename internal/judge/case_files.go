package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

// CaseFile is an internal descriptor for one pinned case file. Inline testdata
// stays outside submission JSON and is authorized at the preview endpoint.
type CaseFile struct {
	Kind     string
	Artifact Artifact
	Inline   *string
}

type CaseFileContext struct {
	Submission
	Files              []CaseFile
	CaseFilesAvailable bool
}

func (s *Service) CaseFiles(actor, submissionID, revisionID uuid.UUID, caseID string) ([]CaseFile, error) {
	view, err := s.CaseFileContext(context.Background(), actor, submissionID, revisionID, caseID)
	return view.Files, err
}

func (s *Service) CaseFileContext(ctx context.Context, actor, submissionID, revisionID uuid.UUID, caseID string) (CaseFileContext, error) {
	if s.db != nil {
		return s.caseFilesDatabase(ctx, actor, submissionID, revisionID, caseID)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	stored := s.items[submissionID]
	if stored == nil {
		return CaseFileContext{}, ErrSubmissionNotFound
	}
	caseFilesAvailable := false
	if stored.ContestID != uuid.Nil {
		_, _, _, allowed, _ := s.submissionContestAccess(actor, stored.ContestID, stored.VirtualParticipationID)
		if !allowed {
			return CaseFileContext{}, ErrSubmissionForbidden
		}
		// The caller uses this entitlement to authorize input and answer previews.
		caseFilesAvailable = true
	}
	if !s.canViewSubmission(actor, stored) {
		return CaseFileContext{}, ErrSubmissionForbidden
	}
	for _, revision := range stored.revisions {
		if revision.ID != revisionID {
			continue
		}
		for _, c := range revision.CaseResults {
			if c.CaseID != caseID {
				continue
			}
			if c.Artifacts == nil {
				return CaseFileContext{Submission: stored.Submission, Files: []CaseFile{}, CaseFilesAvailable: caseFilesAvailable}, nil
			}
			var result []CaseFile
			for _, item := range []struct {
				kind     string
				artifact *Artifact
			}{
				{"input", c.Artifacts.Input}, {"answer", c.Artifacts.Answer},
				{"output", c.Artifacts.Output}, {"stageAOutput", c.Artifacts.StageAOutput},
				{"feed", c.Artifacts.Feed}, {"stderr", c.Artifacts.Stderr}, {"checkerOutput", c.Artifacts.CheckerOutput},
			} {
				if item.artifact == nil {
					continue
				}
				file := CaseFile{Kind: item.kind, Artifact: *item.artifact}
				if file.Artifact.FileID == uuid.Nil && revision.scoreMeta != nil {
					meta := revision.scoreMeta.Cases[caseID]
					if item.kind == "input" {
						text := meta.InputText
						file.Inline = &text
					}
					if item.kind == "answer" {
						text := meta.AnswerText
						file.Inline = &text
					}
				}
				if file.Inline == nil && file.Artifact.FileID != uuid.Nil && file.Artifact.Preview == "" {
					if saved, ok := s.artifacts[file.Artifact.FileID]; ok && saved.SubmissionID == submissionID && saved.Content != "" {
						text := saved.Content
						file.Inline = &text
					}
				}
				result = append(result, file)
			}
			return CaseFileContext{Submission: stored.Submission, Files: result, CaseFilesAvailable: caseFilesAvailable}, nil
		}
	}
	return CaseFileContext{}, ErrSubmissionNotFound
}

// CaseFileTestdataText returns the full inline text pinned to one authorized
// submission revision and case. SQL case contexts deliberately clip these
// values for previews; binary download callers use this narrow projection.
func (s *Service) CaseFileTestdataText(ctx context.Context, actor, submissionID, revisionID uuid.UUID, caseID, kind string) (string, error) {
	if kind != "input" && kind != "answer" {
		return "", ErrSubmissionNotFound
	}
	view, err := s.CaseFileContext(ctx, actor, submissionID, revisionID, caseID)
	if err != nil {
		return "", err
	}
	for _, file := range view.Files {
		if file.Kind == kind && file.Artifact.FileID == uuid.Nil && file.Inline != nil {
			if s.db == nil {
				return *file.Inline, nil
			}
			column := "InputText"
			if kind == "answer" {
				column = "AnswerText"
			}
			var value string
			query := `SELECT COALESCE(r.data->'scoreMeta'->'Cases'->$3->>$4,'') FROM judge.submissions s JOIN judge.revisions r ON r.parent_id=s.id AND r.id=$2 AND r.deleted_at IS NULL WHERE s.id=$1 AND s.deleted_at IS NULL`
			// The cases schema stores inline testdata under score metadata; keep
			// the projection tied to the exact case and named field.
			if err := s.db.QueryRowContext(ctx, query, submissionID.String(), revisionID.String(), caseID, column).Scan(&value); err != nil {
				return "", err
			}
			return value, nil
		}
	}
	return "", ErrSubmissionNotFound
}

// Resolve one case and its pinned metadata. Never deserialize other testcases,
// source, job payloads, evaluation histories or complete output artifacts.
func (s *Service) caseFilesDatabase(ctx context.Context, actor, id, revision uuid.UUID, caseID string) (CaseFileContext, error) {
	var header, rawCase, meta []byte
	err := s.db.QueryRowContext(ctx, `SELECT (s.data->'submission') || jsonb_build_object('problemSlug',COALESCE(p.slug,s.data->'submission'->>'problemSlug')),
 selected.value,
 (r.data->'scoreMeta'->'Cases'->$3)-'InputText'-'AnswerText' || jsonb_build_object(
 'InputText',left(COALESCE(r.data->'scoreMeta'->'Cases'->$3->>'InputText',''),1028),
 'AnswerText',left(COALESCE(r.data->'scoreMeta'->'Cases'->$3->>'AnswerText',''),1028))
 FROM judge.submissions s
 JOIN judge.revisions r ON r.parent_id=s.id AND r.id=$2 AND r.deleted_at IS NULL
 LEFT JOIN problem.problems p ON p.id=(s.data->'submission'->>'problemId')::uuid
 LEFT JOIN LATERAL (SELECT value FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.data->'revision'->'cases')='array' THEN r.data->'revision'->'cases' ELSE '[]'::jsonb END) WHERE value->>'caseId'=$3 LIMIT 1) selected ON true
 WHERE s.id=$1 AND s.deleted_at IS NULL`, id.String(), revision.String(), caseID).Scan(&header, &rawCase, &meta)
	if errors.Is(err, sql.ErrNoRows) {
		return CaseFileContext{}, ErrSubmissionNotFound
	}
	if err != nil {
		return CaseFileContext{}, err
	}
	var submission Submission
	if err := json.Unmarshal(header, &submission); err != nil {
		return CaseFileContext{}, err
	}
	next := NewService(s.problems, s.identities)
	next.contestVisibility = s.contestVisibility
	stored := &StoredSubmission{Submission: submission, revisions: []SubmissionRevision{{ID: revision}}}
	if submission.BatchID != uuid.Nil {
		var cID, oID uuid.UUID
		if batchErr := s.db.QueryRowContext(ctx, `SELECT contest_id::uuid,owner_id FROM judge.contest_batches WHERE id=$1`, submission.BatchID).Scan(&cID, &oID); batchErr == nil {
			stored.batchContestID = cID
			stored.batchOwnerID = oID
		} else if !errors.Is(batchErr, sql.ErrNoRows) {
			return CaseFileContext{}, batchErr
		}
	}
	storedCaseFilesAvailable := false
	if submission.ContestID != uuid.Nil {
		_, _, _, allowed, _ := s.submissionContestAccess(actor, submission.ContestID, submission.VirtualParticipationID)
		if !allowed {
			return CaseFileContext{}, ErrSubmissionForbidden
		}
		storedCaseFilesAvailable = true
	}
	if !next.canViewSubmission(actor, stored) {
		return CaseFileContext{}, ErrSubmissionForbidden
	}
	if len(rawCase) == 0 {
		return CaseFileContext{}, ErrSubmissionNotFound
	}
	var record CaseRecord
	if err := json.Unmarshal(rawCase, &record); err != nil {
		return CaseFileContext{}, err
	}
	stored.revisions[0].CaseResults = []CaseRecord{record}
	if len(meta) > 0 && string(meta) != "null" {
		var value scoreCaseMeta
		if err := json.Unmarshal(meta, &value); err != nil {
			return CaseFileContext{}, err
		}
		stored.revisions[0].scoreMeta = &scoreSnapshot{Cases: map[string]scoreCaseMeta{caseID: value}}
	}
	if record.Artifacts != nil {
		for _, artifact := range []*Artifact{record.Artifacts.Output, record.Artifacts.StageAOutput, record.Artifacts.Feed, record.Artifacts.Stderr, record.Artifacts.CheckerOutput} {
			if artifact == nil || artifact.FileID == uuid.Nil || artifact.Preview != "" || artifact.Bytes == 0 {
				continue
			}
			var text string
			var size int64
			err := s.db.QueryRowContext(ctx, `SELECT left(data->>'Content',1028),octet_length(data->>'Content') FROM judge.artifacts WHERE id=$1 AND parent_id=$2 AND deleted_at IS NULL`, artifact.FileID.String(), id.String()).Scan(&text, &size)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return CaseFileContext{}, err
			}
			// New result refs have a judge.artifacts association row with no
			// copied object body. Keep their declared size and let the authorized
			// storage preview endpoint read a bounded prefix from judge_artifact.
			if size == 0 && artifact.Bytes > 0 {
				continue
			}
			artifact.Bytes = size
			next.artifacts[artifact.FileID] = storedArtifact{Content: text, SubmissionID: id}
		}
	}
	next.items[id] = stored
	result, err := next.CaseFileContext(ctx, actor, id, revision, caseID)
	result.CaseFilesAvailable = storedCaseFilesAvailable
	return result, err
}
