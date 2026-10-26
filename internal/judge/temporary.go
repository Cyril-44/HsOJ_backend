package judge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

const MaxTemporaryCases = 500
const MaxTemporaryBytes = int64(128 << 20)

type TemporaryCaseInput struct {
	Name         string    `json:"name"`
	InputFileID  uuid.UUID `json:"inputFileId"`
	AnswerFileID uuid.UUID `json:"answerFileId"`
}
type TemporaryInput struct {
	TimeLimitMS   int                  `json:"timeLimitMs"`
	MemoryLimitKB int                  `json:"memoryLimitKb"`
	Checker       string               `json:"checker"`
	Cases         []TemporaryCaseInput `json:"cases"`
	fingerprint   string
}

// TemporarySnapshot pins only execution configuration and file references.
// It is stored with the submission, never in the problem catalog.
type TemporarySnapshot struct {
	Revision problem.Revision         `json:"revision"`
	Testdata problem.TestDataRevision `json:"testdata"`
	Cases    []TemporaryCaseInput     `json:"cases"`
}

// ValidateTemporaryConfiguration sets defaults and validates resource bounds before file uploads.
func ValidateTemporaryConfiguration(input *TemporaryInput) error {
	if input.TimeLimitMS == 0 {
		input.TimeLimitMS = 1000
	}
	if input.MemoryLimitKB == 0 {
		input.MemoryLimitKB = 262144
	}
	if input.Checker == "" {
		input.Checker = "token"
	}
	if input.TimeLimitMS < 100 || input.TimeLimitMS > problem.MaxTimeLimitMS || input.MemoryLimitKB < 1024 || input.MemoryLimitKB > 8*1024*1024 || input.Checker != "token" && input.Checker != "default" {
		return ErrInvalidSubmission
	}
	return nil
}

func (s *Service) temporaryInputs(actor uuid.UUID, input *TemporaryInput, language string) (problem.ProblemDetail, problem.TestDataRevision, *TemporarySnapshot, error) {
	if ValidateTemporaryConfiguration(input) != nil || len(input.Cases) == 0 || len(input.Cases) > MaxTemporaryCases || !validSubmissionLanguage(language) {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, nil, ErrInvalidSubmission
	}
	objects, _, err := s.objectPipeline()
	if err != nil {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, nil, err
	}
	now := time.Now().UTC()
	revisionID, testID, groupID := uuid.New(), uuid.New(), uuid.New()
	group := problem.Group{ID: groupID, TestdataID: testID, Name: "temporary", Ordinal: 1, Score: 100, ScoringType: "sum"}
	names := map[string]bool{}
	var total int64
	digests := []string{}
	for index, item := range input.Cases {
		if strings.TrimSpace(item.Name) == "" || len(item.Name) > 128 || names[item.Name] {
			return problem.ProblemDetail{}, problem.TestDataRevision{}, nil, ErrInvalidSubmission
		}
		names[item.Name] = true
		digests = append(digests, item.Name)
		for _, id := range []uuid.UUID{item.InputFileID, item.AnswerFileID} {
			object, ok := objects.Record(id.String())
			if id == uuid.Nil || !ok || object.Category != "userdata" || object.OwnerID != actor || object.Bytes < 0 || object.Bytes > 64<<20 {
				return problem.ProblemDetail{}, problem.TestDataRevision{}, nil, ErrInvalidSubmission
			}
			total += object.Bytes
			if total > MaxTemporaryBytes {
				return problem.ProblemDetail{}, problem.TestDataRevision{}, nil, ErrInvalidSubmission
			}
			digests = append(digests, object.SHA256)
		}
		group.Cases = append(group.Cases, problem.Case{ID: uuid.New(), TestdataID: testID, GroupID: groupID, Ordinal: index + 1, Type: "traditional", Input: problem.Asset{FileID: item.InputFileID}, ExpectedOutput: problem.Asset{FileID: item.AnswerFileID}})
	}
	languageID, version, _ := problem.SplitLanguageRef(language)
	revision := problem.Revision{ID: revisionID, RevisionNo: 1, TypeCode: "traditional", TypeConfig: map[string]any{"checker": map[string]any{"kind": input.Checker}}, TimeLimitMS: input.TimeLimitMS, MemoryLimitKB: input.MemoryLimitKB, State: problem.StateActive, PublishedAt: &now, CreatedAt: now, CreatedBy: actor}
	tests := problem.TestDataRevision{ID: testID, ProblemRevisionID: revisionID, RevisionNo: 1, CreatedBy: actor, CreatedAt: now, PublishedAt: &now, Groups: []problem.Group{group}}
	detail := problem.ProblemDetail{ProblemSummary: problem.ProblemSummary{Problem: problem.Problem{OwnerID: actor, CurrentRevisionID: revisionID, Languages: []problem.ProblemLanguage{{Language: languageID, Version: version}}}, CurrentRevision: revision}, Revisions: []problem.Revision{revision}}
	snapshot := &TemporarySnapshot{revision, tests, append([]TemporaryCaseInput(nil), input.Cases...)}
	raw, _ := json.Marshal(struct {
		Time, Memory int
		Checker      string
		Digests      []string
	}{input.TimeLimitMS, input.MemoryLimitKB, input.Checker, digests})
	hash := sha256.Sum256(raw)
	input.fingerprint = hex.EncodeToString(hash[:])
	return detail, tests, snapshot, nil
}
