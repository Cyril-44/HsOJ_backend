package judge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

const MaxTemporaryCases = 500
const MaxTemporaryBytes = int64(128 << 20)
const MaxTemporaryFiles = 1064

type TemporaryFile struct {
	Name   string    `json:"name"`
	FileID uuid.UUID `json:"fileId"`
}
type TemporaryCaseInput struct {
	Name         string    `json:"name"`
	InputFileID  uuid.UUID `json:"inputFileId"`
	AnswerFileID uuid.UUID `json:"answerFileId"`
}
type TemporaryInput struct {
	TypeCode      string          `json:"typeCode"`
	SourceFileID  uuid.UUID       `json:"sourceFileId"`
	Source        string          `json:"source,omitempty"`
	TimeLimitMS   int             `json:"timeLimitMs"`
	MemoryLimitKB int             `json:"memoryLimitKb"`
	Files         []TemporaryFile `json:"files"`
	fingerprint   string
}

// The private submission pins execution configuration, source and data together.
// Uploaded UUIDs are never interpreted as public assets or problem references.
type TemporarySnapshot struct {
	Revision     problem.Revision         `json:"revision"`
	Testdata     problem.TestDataRevision `json:"testdata"`
	Cases        []TemporaryCaseInput     `json:"cases"`
	SourceFileID uuid.UUID                `json:"sourceFileId"`
}

func ValidateTemporaryConfiguration(input *TemporaryInput) error {
	if input.TimeLimitMS == 0 {
		input.TimeLimitMS = 1000
	}
	if input.MemoryLimitKB == 0 {
		input.MemoryLimitKB = 262144
	}
	if input.TypeCode != "traditional" && input.TypeCode != "interactive" || input.TimeLimitMS < 100 || input.TimeLimitMS > problem.MaxTimeLimitMS || input.MemoryLimitKB < 1024 || input.MemoryLimitKB > 8*1024*1024 {
		return ErrInvalidSubmission
	}
	return nil
}

func (s *Service) temporaryInputs(ctx context.Context, actor uuid.UUID, input *TemporaryInput, language string) (problem.ProblemDetail, problem.TestDataRevision, *TemporarySnapshot, string, error) {
	fail := func() (problem.ProblemDetail, problem.TestDataRevision, *TemporarySnapshot, string, error) {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, nil, "", ErrInvalidSubmission
	}
	inline := input.Source != ""
	if ValidateTemporaryConfiguration(input) != nil || inline == (input.SourceFileID != uuid.Nil) || len(input.Source) > 1<<20 || inline && strings.TrimSpace(input.Source) == "" || len(input.Files) < 2 || len(input.Files) > MaxTemporaryFiles || !validSubmissionLanguage(language) {
		return fail()
	}
	objects, _, err := s.objectPipeline()
	if err != nil {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, nil, "", err
	}
	files := append([]TemporaryFile(nil), input.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	config := problem.JudgeConfig{}
	pairs := map[string]*TemporaryCaseInput{}
	names, ids := map[string]bool{}, map[uuid.UUID]bool{}
	sourceFound := inline
	total := int64(len(input.Source))
	digests := []string{}
	for _, file := range files {
		if !problem.ValidSubmissionFileName(file.Name) || names[file.Name] || ids[file.FileID] {
			return fail()
		}
		names[file.Name], ids[file.FileID] = true, true
		object, ok := objects.Record(file.FileID.String())
		artifact, artifactErr := s.IsJudgeArtifact(file.FileID)
		if artifactErr != nil || artifact || file.FileID == uuid.Nil || !ok || object.Category != "userdata" || object.OwnerID != actor || object.Bytes < 0 || object.Bytes > 64<<20 {
			return fail()
		}
		total += object.Bytes
		if total > MaxTemporaryBytes {
			return fail()
		}
		digests = append(digests, file.Name, object.SHA256)
		asset := problem.JudgeAsset{FileID: file.FileID}
		lower := strings.ToLower(file.Name)
		switch {
		case file.FileID == input.SourceFileID:
			if lower == "checker.cpp" || lower == "interactor.cpp" || strings.HasSuffix(lower, ".in") || strings.HasSuffix(lower, ".out") || strings.HasSuffix(lower, ".ans") || strings.HasSuffix(lower, ".h") || strings.HasSuffix(lower, ".hpp") || object.Bytes == 0 || object.Bytes > 1<<20 {
				return fail()
			}
			sourceFound = true
			digests = append(digests, "source")
		case file.Name == "checker.cpp":
			if object.Bytes == 0 || object.Bytes > 1<<20 {
				return fail()
			}
			config.Checker = &problem.JudgeChecker{Kind: "testlib", Source: &asset}
		case file.Name == "interactor.cpp":
			if input.TypeCode != "interactive" || object.Bytes == 0 || object.Bytes > 1<<20 {
				return fail()
			}
			config.Interactor = &asset
		case strings.HasSuffix(lower, ".h") || strings.HasSuffix(lower, ".hpp"):
			if object.Bytes > 1<<20 || len(config.Headers) >= 32 {
				return fail()
			}
			config.Headers = append(config.Headers, problem.JudgeHeader{Name: file.Name, Source: asset})
		default:
			dot := strings.LastIndexByte(lower, '.')
			if dot < 1 {
				return fail()
			}
			ext := lower[dot:]
			if ext != ".in" && ext != ".out" && ext != ".ans" {
				return fail()
			}
			name := file.Name[:dot]
			pair := pairs[name]
			if pair == nil {
				pair = &TemporaryCaseInput{Name: name}
				pairs[name] = pair
			}
			if ext == ".in" {
				if pair.InputFileID != uuid.Nil {
					return fail()
				}
				pair.InputFileID = file.FileID
			} else {
				if pair.AnswerFileID != uuid.Nil {
					return fail()
				}
				pair.AnswerFileID = file.FileID
			}
		}
	}
	if !sourceFound || len(pairs) == 0 || len(pairs) > MaxTemporaryCases || problem.ValidateJudgeConfig(input.TypeCode, config) != nil {
		return fail()
	}
	source := input.Source
	if !inline {
		source, err = objects.Get(ctx, input.SourceFileID.String())
		if err != nil {
			return problem.ProblemDetail{}, problem.TestDataRevision{}, nil, "", err
		}
	}
	if len(source) > 1<<20 || strings.TrimSpace(source) == "" {
		return fail()
	}
	if inline {
		hash := sha256.Sum256([]byte(source))
		digests = append(digests, "inline_source", hex.EncodeToString(hash[:]))
	}
	now := time.Now().UTC()
	revisionID, testID, groupID := uuid.New(), uuid.New(), uuid.New()
	group := problem.Group{ID: groupID, TestdataID: testID, Name: "temporary", Ordinal: 1, Score: 100, ScoringType: "sum"}
	cases := make([]TemporaryCaseInput, 0, len(pairs))
	for _, pair := range pairs {
		if pair.InputFileID == uuid.Nil || input.TypeCode == "traditional" && pair.AnswerFileID == uuid.Nil {
			return fail()
		}
		cases = append(cases, *pair)
	}
	sort.Slice(cases, func(i, j int) bool { return cases[i].Name < cases[j].Name })
	for index, item := range cases {
		group.Cases = append(group.Cases, problem.Case{ID: uuid.New(), TestdataID: testID, GroupID: groupID, Ordinal: index + 1, Type: input.TypeCode, Input: problem.Asset{FileID: item.InputFileID}, ExpectedOutput: problem.Asset{FileID: item.AnswerFileID}, Config: map[string]any{"recordInteraction": true}})
	}
	rawConfig, _ := json.Marshal(config)
	configMap := map[string]any{}
	_ = json.Unmarshal(rawConfig, &configMap)
	revision := problem.Revision{ID: revisionID, RevisionNo: 1, TypeCode: input.TypeCode, TypeConfig: configMap, TimeLimitMS: input.TimeLimitMS, MemoryLimitKB: input.MemoryLimitKB, State: problem.StateActive, PublishedAt: &now, CreatedAt: now, CreatedBy: actor}
	tests := problem.TestDataRevision{ID: testID, ProblemRevisionID: revisionID, RevisionNo: 1, CreatedBy: actor, CreatedAt: now, PublishedAt: &now, Groups: []problem.Group{group}}
	languageID, version, _ := problem.SplitLanguageRef(language)
	detail := problem.ProblemDetail{ProblemSummary: problem.ProblemSummary{Problem: problem.Problem{OwnerID: actor, CurrentRevisionID: revisionID, Languages: []problem.ProblemLanguage{{Language: languageID, Version: version}}}, CurrentRevision: revision}, Revisions: []problem.Revision{revision}}
	snapshot := &TemporarySnapshot{Revision: revision, Testdata: tests, Cases: cases, SourceFileID: input.SourceFileID}
	raw, _ := json.Marshal(struct {
		Type         string
		Time, Memory int
		Digests      []string
	}{input.TypeCode, input.TimeLimitMS, input.MemoryLimitKB, digests})
	hash := sha256.Sum256(raw)
	input.fingerprint = hex.EncodeToString(hash[:])
	return detail, tests, snapshot, source, nil
}
