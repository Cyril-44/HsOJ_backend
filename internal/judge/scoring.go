package judge

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

// Verdict codes normalised to the SubmissionVerdict contract enum.  Workers
// may emit legacy spellings (time_limit, memory_limit, queued…); the API
// normalises both revision- and case-level verdicts so the frontend never
// sees free text.
func VerdictCode(verdict string) string {
	switch strings.ToLower(strings.TrimSpace(verdict)) {
	case "accepted":
		return "accepted"
	case "wrong_answer":
		return "wrong_answer"
	case "time_limit", "time_limit_exceeded", "tle":
		return "time_limit_exceeded"
	case "memory_limit", "memory_limit_exceeded", "mle":
		return "memory_limit_exceeded"
	case "output_limit_exceeded", "ole":
		return "output_limit_exceeded"
	case "runtime_error", "re":
		return "runtime_error"
	case "compile_error", "ce":
		return "compile_error"
	case "uke", "unknown_error":
		return "uke"
	case "system_error", "judgement_failed", "skipped":
		if strings.ToLower(strings.TrimSpace(verdict)) == "skipped" {
			return "skipped"
		}
		return "system_error"
	case "queued", "compiling", "running", "pending", "":
		return "pending"
	default:
		return "system_error"
	}
}

// Artifact is the persisted-case-artifact contract: preview carries the
// first 1 KiB of the content; fileId downloads the full copy through
// GET /files/{id}/download-url.
type Artifact struct {
	CaptureTruncated bool      `json:"captureTruncated,omitempty"`
	Preview          string    `json:"preview,omitempty"`
	Truncated        bool      `json:"truncated"`
	Bytes            int64     `json:"bytes,omitempty"`
	FileID           uuid.UUID `json:"fileId,omitzero"`
}

// Artifacts are per-case files, present per problem type: traditional —
// input/output/answer/stderr/checkerOutput; interactive — feed/output/
// stderr/checkerOutput; output_only — answer/output/checkerOutput.
type Artifacts struct {
	StageAOutput  *Artifact `json:"stageAOutput,omitempty"`
	Input         *Artifact `json:"input,omitempty"`
	Feed          *Artifact `json:"feed,omitempty"`
	Output        *Artifact `json:"output,omitempty"`
	Answer        *Artifact `json:"answer,omitempty"`
	Stderr        *Artifact `json:"stderr,omitempty"`
	CheckerOutput *Artifact `json:"checkerOutput,omitempty"`
}

// SubtaskResult aggregates case scores per test group ("subtask") using the
// group's scoring type.
type SubtaskResult struct {
	Name        string  `json:"name"`
	Ordinal     int     `json:"ordinal"`
	Score       float64 `json:"score"`
	MaxScore    float64 `json:"maxScore"`
	VerdictCode string  `json:"verdictCode,omitempty"`
}

const artifactPreviewLimit = 1024
const submissionFullScore = 100.0

// storedArtifact is one persisted artifact copy in the in-memory object
// store; submissionID drives download visibility.
type storedArtifact struct {
	Content      string
	SubmissionID uuid.UUID
}

// scoreCaseMeta is the per-case scoring snapshot pinned at submit time.
type scoreCaseMeta struct {
	GroupName    string
	GroupOrdinal int
	MaxScore     float64
	InputBytes   int64
	AnswerBytes  int64
	InputFileID  uuid.UUID
	AnswerFileID uuid.UUID
	InputText    string
	AnswerText   string
}

type scoreGroupMeta struct {
	Name        string
	Ordinal     int
	ScoringType string
	MaxScore    float64
	CaseIDs     []string
	// DependencyNames lists the subtasks that must all be fully accepted
	// before this group scores (multi-dependency; resolved from the pinned
	// testdata revision's group ids).
	DependencyNames []string
}

// scoreSnapshot pins the scoring model of the linked testdata revision (and
// the problem type for artifact subsets) inside the submission revision.
// Later testdata edits never rewrite historical scores; a rejudge snapshots
// anew.
type scoreSnapshot struct {
	CommunicationMode string
	ProblemType       string
	TotalMax          float64
	Cases             map[string]scoreCaseMeta
	Groups            []scoreGroupMeta
}

// buildScoreSnapshot derives per-case and per-subtask full scores.  Score
// resolution is explicit-first: a case with a direct score is worth exactly
// that many points; otherwise a group with a direct score splits its
// remainder (group score minus explicit case scores) across its unscored
// cases by relative weight.  Cases without any direct score keep the weight
// model: they share the remainder of the 100-point total (100 − Σ explicitly
// scored points; the whole 100 when nothing is explicit) proportionally to
// groupWeight x caseWeight — identical to the legacy model whenever no
// direct scores exist.  The submission's maxScore is the sum of the subtask
// maxima.
func problemScoreSnapshot(revision problem.Revision, data problem.TestDataRevision) *scoreSnapshot {
	snapshot := buildScoreSnapshot(revision.TypeCode, data)
	config, err := problem.ParseJudgeConfig(revision.TypeConfig)
	if err == nil && config.Communication != nil {
		snapshot.CommunicationMode = config.Communication.Mode
	}
	return snapshot
}

func buildScoreSnapshot(problemType string, testdata problem.TestDataRevision) *scoreSnapshot {
	snapshot := &scoreSnapshot{
		ProblemType: problemType,
		Cases:       map[string]scoreCaseMeta{},
	}
	idsToName := map[uuid.UUID]string{}
	for _, group := range testdata.Groups {
		idsToName[group.ID] = group.Name
	}
	// 无权重模型：组分即 subtask 总分。Sum（按测试点累加）把组内分数
	// 平均分摊到每个测试点；Min 整组取组分的通过率折算。题目总分 =
	// 各组分数之和。
	total := 0.0
	for _, group := range testdata.Groups {
		meta := scoreGroupMeta{
			Name: group.Name, Ordinal: group.Ordinal, ScoringType: "sum",
			MaxScore: group.Score,
		}
		if group.ScoringType == "group_min" {
			meta.ScoringType = "group_min"
		}
		for _, id := range group.DependencyGroupIDs {
			if name, ok := idsToName[id]; ok {
				meta.DependencyNames = append(meta.DependencyNames, name)
			}
		}
		// Sum：每点 = 组分/n。Min：每点满分记组分，points/max 即 worker
		// 百分比，聚合时取最弱百分比折算组分。
		casePoints := group.Score
		if n := len(group.Cases); n > 0 && meta.ScoringType != "group_min" {
			casePoints = group.Score / float64(n)
		}
		for _, testCase := range group.Cases {
			caseID := testCase.ID.String()
			snapshot.Cases[caseID] = scoreCaseMeta{
				GroupName:    group.Name,
				GroupOrdinal: group.Ordinal,
				MaxScore:     casePoints,
				InputText:    testCase.Input.Text,
				InputFileID:  testCase.Input.FileID,
				AnswerFileID: testCase.ExpectedOutput.FileID,
				InputBytes:   int64(len(testCase.Input.Text)),
				AnswerBytes:  int64(len(testCase.ExpectedOutput.Text)),
				AnswerText:   testCase.ExpectedOutput.Text,
			}
			caseMeta := snapshot.Cases[caseID]
			if caseMeta.InputFileID != uuid.Nil {
				caseMeta.InputText = ""
			}
			if caseMeta.AnswerFileID != uuid.Nil {
				caseMeta.AnswerText = ""
			}
			snapshot.Cases[caseID] = caseMeta
			meta.CaseIDs = append(meta.CaseIDs, caseID)
		}
		snapshot.Groups = append(snapshot.Groups, meta)
		total += group.Score
	}
	snapshot.TotalMax = total
	return snapshot
}

// previewOf clips a preview to the artifact preview budget.
func previewOf(content string) (string, bool) {
	if len(content) > artifactPreviewLimit {
		end := artifactPreviewLimit
		for end > 0 && !utf8.RuneStart(content[end]) {
			end--
		}
		return content[:end], true
	}
	return content, false
}

// storeArtifact persists one artifact copy and returns its wire form.
func (s *Service) storeArtifactLocked(submissionID uuid.UUID, content string) *Artifact {
	if content == "" {
		return nil
	}
	preview, truncated := previewOf(content)
	// MinIO-backed path: bytes to the object store, only the uuid kept.
	if s.objects != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if object, err := s.objects.Put(ctx, s.items[submissionID].UserID, s.items[submissionID].ProblemSlug, content, "text/plain; charset=utf-8"); err == nil {
			if parsed, parseErr := uuid.Parse(object.ID); parseErr == nil {
				if s.artifacts == nil {
					s.artifacts = map[uuid.UUID]storedArtifact{}
				}
				// Empty content: the bytes live in the object store; the
				// registry row only anchors download visibility.
				s.artifacts[parsed] = storedArtifact{SubmissionID: submissionID}

				return &Artifact{Preview: preview, Truncated: truncated, Bytes: object.Bytes, FileID: parsed}
			}
		}
	}
	fileID := uuid.New()
	if s.artifacts == nil {
		s.artifacts = map[uuid.UUID]storedArtifact{}
	}
	s.artifacts[fileID] = storedArtifact{Content: content, SubmissionID: submissionID}

	return &Artifact{
		Preview: preview, Truncated: truncated,
		Bytes: int64(len(content)), FileID: fileID,
	}
}

// materializeArtifacts builds the per-type artifact subset for one case:
// Input and answer expose metadata from the pinned snapshot, retaining the
// original testdata download policy. Output, stderr, feed and checker output
// come from the worker report and are stored as submission artifacts.
func (s *Service) materializeArtifactsLocked(submissionID uuid.UUID, snapshot *scoreSnapshot, caseReport CaseResult) *Artifacts {
	if snapshot == nil {
		return nil
	}
	artifacts := &Artifacts{}
	putPreview := func(target **Artifact, preview *CaseArtifactPreview) {
		if preview != nil {
			text := boundedCasePreview(preview.Preview)
			bounded := text != preview.Preview
			bytes := preview.Bytes
			if bytes < int64(len(text)) {
				bytes = int64(len(text))
			}
			*target = &Artifact{Preview: text, Bytes: bytes, Truncated: preview.Truncated || bounded || int64(len(text)) < bytes}
		}
	}
	// Input/answer retain the original testdata policy. Never inline their
	// contents or copy them into a more permissive userdata artifact.
	putTestData := func(target **Artifact, id uuid.UUID, content string) {
		if id == uuid.Nil {
			if content != "" {
				*target = &Artifact{Bytes: int64(len(content))}
			}
			return
		}
		artifact := &Artifact{FileID: id}
		if s.objects != nil {
			if record, ok := s.objects.Record(id.String()); ok {
				artifact.Bytes = record.Bytes
			}
		}
		*target = artifact
	}
	problemType := snapshot.ProblemType
	if problemType == "communication" && snapshot.CommunicationMode == "single_source" {
		problemType = "interactive"
	}
	switch problemType {
	case "interactive":
		putPreview(&artifacts.Feed, caseReport.FeedPreview)
		putPreview(&artifacts.Output, caseReport.OutputPreview)
		putPreview(&artifacts.Stderr, caseReport.StderrPreview)
		putPreview(&artifacts.CheckerOutput, caseReport.CheckerOutputPreview)
	case "communication":
		meta := snapshot.Cases[caseReport.CaseID]
		putTestData(&artifacts.Input, meta.InputFileID, meta.InputText)
		putTestData(&artifacts.Answer, meta.AnswerFileID, meta.AnswerText)
		putPreview(&artifacts.StageAOutput, caseReport.StageAOutputPreview)
		putPreview(&artifacts.Output, caseReport.OutputPreview)
		putPreview(&artifacts.Stderr, caseReport.StderrPreview)
		putPreview(&artifacts.CheckerOutput, caseReport.CheckerOutputPreview)
	case "output_only":
		putTestData(&artifacts.Answer, snapshot.Cases[caseReport.CaseID].AnswerFileID, snapshot.Cases[caseReport.CaseID].AnswerText)
		putPreview(&artifacts.Output, caseReport.OutputPreview)
		putPreview(&artifacts.CheckerOutput, caseReport.CheckerOutputPreview)
	default: // traditional
		meta := snapshot.Cases[caseReport.CaseID]
		putTestData(&artifacts.Input, meta.InputFileID, meta.InputText)
		putPreview(&artifacts.Output, caseReport.OutputPreview)
		putTestData(&artifacts.Answer, meta.AnswerFileID, meta.AnswerText)
		putPreview(&artifacts.Stderr, caseReport.StderrPreview)
		putPreview(&artifacts.CheckerOutput, caseReport.CheckerOutputPreview)
	}
	for _, entry := range []struct {
		artifact  **Artifact
		truncated bool
	}{{&artifacts.Output, caseReport.OutputTruncated}, {&artifacts.Feed, caseReport.FeedTruncated}, {&artifacts.StageAOutput, caseReport.StageAOutputTruncated}} {
		if entry.truncated {
			if *entry.artifact == nil {
				*entry.artifact = &Artifact{}
			}
			(*entry.artifact).CaptureTruncated = true
		}
	}
	return artifacts
}

func boundedCasePreview(value string) string {
	value = strings.ToValidUTF8(value, "�")
	value = strings.ReplaceAll(value, "\x00", "�")
	if len(value) <= artifactPreviewLimit {
		return value
	}
	end := artifactPreviewLimit
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}

func sanitizeCaseArtifactPreview(preview *CaseArtifactPreview) {
	if preview == nil {
		return
	}
	original := preview.Preview
	preview.Preview = boundedCasePreview(original)
	if preview.Bytes < int64(len(preview.Preview)) {
		preview.Bytes = int64(len(preview.Preview))
	}
	preview.Truncated = preview.Truncated || preview.Preview != original || int64(len(preview.Preview)) < preview.Bytes
}

func sanitizeCaseResultPreviews(result *JobResult) {
	for i := range result.CaseResults {
		caseResult := &result.CaseResults[i]
		sanitizeCaseArtifactPreview(caseResult.OutputPreview)
		sanitizeCaseArtifactPreview(caseResult.FeedPreview)
		sanitizeCaseArtifactPreview(caseResult.StageAOutputPreview)
		sanitizeCaseArtifactPreview(caseResult.StderrPreview)
		sanitizeCaseArtifactPreview(caseResult.CheckerOutputPreview)
	}
}

// aggregateSubtasks rolls case points up per group.  Worker case scores are
// percentages (0-100); casePoints carries the points they convert to under
// the pinned snapshot.  group_min is all-or-nothing: the subtask earns
// maxScore × the weakest case's percentage (0 unless every case passes).
// partialCases records AC scores below 100% before conversion to weighted points.
func aggregateSubtasks(snapshot *scoreSnapshot, caseScores map[string]float64, caseVerdicts map[string]string, partialCases map[string]bool) []SubtaskResult {
	if snapshot == nil {
		return nil
	}
	out := make([]SubtaskResult, 0, len(snapshot.Groups))
	nonFull := make([]bool, len(snapshot.Groups))
	for i, group := range snapshot.Groups {
		result := SubtaskResult{Name: group.Name, Ordinal: group.Ordinal, MaxScore: group.MaxScore, VerdictCode: "accepted"}
		minPercent := -1.0
		pending := false
		for _, caseID := range group.CaseIDs {
			points := caseScores[caseID]
			result.Score += points
			percent := 100.0 // zero-score cases never gate the group
			if max := snapshot.Cases[caseID].MaxScore; max > 0 {
				percent = points / max * 100
			}
			if minPercent < 0 || percent < minPercent {
				minPercent = percent
			}
			switch verdict := caseVerdicts[caseID]; verdict {
			case "", "pending":
				pending = true
			case "accepted":
				nonFull[i] = nonFull[i] || partialCases[caseID]
			case "skipped":
				nonFull[i] = true
			default:
				nonFull[i] = true
				if result.VerdictCode == "accepted" {
					result.VerdictCode = verdict
				}
			}
		}
		if pending && result.VerdictCode == "accepted" {
			result.VerdictCode = "pending"
		}
		if group.ScoringType == "group_min" {
			result.Score = group.MaxScore * minPercent / 100
			if result.Score < 0 {
				result.Score = 0
			}
		}
		out = append(out, result)
	}
	// An observed non-full result invalidates all dependents, including any
	// cycle containing the failed group. Pending cases do not prove failure.
	index := make(map[string]int, len(snapshot.Groups))
	for i, group := range snapshot.Groups {
		index[group.Name] = i
	}
	dependents := make([][]int, len(out))
	markBlocked := func(i int) {
		out[i].Score = 0
		out[i].VerdictCode = "dependency_failed"
	}
	for i, group := range snapshot.Groups {
		for _, dep := range group.DependencyNames {
			if j, ok := index[dep]; ok {
				dependents[j] = append(dependents[j], i)
			} else {
				markBlocked(i)
				nonFull[i] = true
			}
		}
	}
	var failed []int
	for i, bad := range nonFull {
		if bad {
			failed = append(failed, i)
		}
	}
	for head := 0; head < len(failed); head++ {
		for _, child := range dependents[failed[head]] {
			markBlocked(child)
			if !nonFull[child] {
				nonFull[child] = true
				failed = append(failed, child)
			}
		}
	}
	return out
}
