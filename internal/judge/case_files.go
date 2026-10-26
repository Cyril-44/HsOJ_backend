package judge

import "github.com/google/uuid"

// CaseFile is an internal descriptor for one pinned case file. Inline testdata
// stays outside submission JSON and is authorized at the preview endpoint.
type CaseFile struct {
	Kind     string
	Artifact Artifact
	Inline   *string
}

func (s *Service) CaseFiles(actor, submissionID, revisionID uuid.UUID, caseID string) ([]CaseFile, error) {
	if s.db != nil {
		var result []CaseFile
		err := s.runDatabase(submissionID.String(), actor, false, "CaseFiles", "", func(rows *Service) error {
			var err error
			result, err = rows.CaseFiles(actor, submissionID, revisionID, caseID)
			return err
		})
		return result, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored := s.items[submissionID]
	if stored == nil {
		return nil, ErrSubmissionNotFound
	}
	if stored.ContestID != uuid.Nil {
		return nil, ErrSubmissionForbidden
	}
	if !s.canViewSubmission(actor, stored) {
		return nil, ErrSubmissionForbidden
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
				return []CaseFile{}, nil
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
			return result, nil
		}
	}
	return nil, ErrSubmissionNotFound
}
