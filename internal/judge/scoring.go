package judge

import (
	"context"
	"strings"
	"time"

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
	Preview   string    `json:"preview,omitempty"`
	Truncated bool      `json:"truncated"`
	Bytes     int64     `json:"bytes,omitempty"`
	FileID    uuid.UUID `json:"fileId,omitempty"`
}

// Artifacts are per-case files, present per problem type: traditional —
// input/output/answer/stderr/checkerOutput; interactive — feed/output/
// stderr/checkerOutput; output_only — answer/output/checkerOutput.
type Artifacts struct {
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
	ProblemType string
	TotalMax    float64
	Cases       map[string]scoreCaseMeta
	Groups      []scoreGroupMeta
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
func buildScoreSnapshot(problemType string, testdata problem.TestDataRevision) *scoreSnapshot {
	snapshot := &scoreSnapshot{
		ProblemType: problemType,
		TotalMax:    submissionFullScore,
		Cases:       map[string]scoreCaseMeta{},
	}
	idsToName := map[uuid.UUID]string{}
	for _, group := range testdata.Groups {
		idsToName[group.ID] = group.Name
	}
	// Pass 1: per-group residual splits (explicit cases keep their value,
	// the rest split the remainder) plus the legacy bookkeeping — the weight
	// mass of weight-driven cases and the points already claimed by direct
	// scores.
	type groupPlan struct {
		meta                 scoreGroupMeta
		residual, residualWt float64
	}
	plans := make([]groupPlan, 0, len(testdata.Groups))
	legacyWeight, deducted := 0.0, 0.0
	for _, group := range testdata.Groups {
		plan := groupPlan{meta: scoreGroupMeta{
			Name: group.Name, Ordinal: group.Ordinal, ScoringType: "sum",
		}}
		if group.ScoringType == "group_min" {
			plan.meta.ScoringType = "group_min"
		}
		for _, id := range group.DependencyGroupIDs {
			if name, ok := idsToName[id]; ok {
				plan.meta.DependencyNames = append(plan.meta.DependencyNames, name)
			}
		}
		if group.Score > 0 {
			plan.residual = group.Score
			for _, testCase := range group.Cases {
				if testCase.Score > 0 {
					plan.residual -= testCase.Score
					continue
				}
				weight := max(testCase.Weight, 1)
				plan.residualWt += weight
			}
			if plan.residual < 0 {
				plan.residual = 0
			}
		}
		groupWeight := max(group.ScoreWeight, 1)
		for _, testCase := range group.Cases {
			weight := max(testCase.Weight, 1)
			switch {
			case testCase.Score > 0:
				deducted += testCase.Score
			case group.Score > 0:
				deducted += plan.residual * weight / plan.residualWt
			default:
				legacyWeight += groupWeight * weight
			}
		}
		plans = append(plans, plan)
	}
	legacyPool := submissionFullScore - deducted
	if legacyPool < 0 {
		legacyPool = 0
	}
	// Pass 2: materialize the pinned case metadata with the resolved maxima.
	total := 0.0
	for gi, group := range testdata.Groups {
		plan := &plans[gi]
		groupWeight := max(group.ScoreWeight, 1)
		for _, testCase := range group.Cases {
			weight := max(testCase.Weight, 1)
			caseID := testCase.ID.String()
			var maxScore float64
			switch {
			case testCase.Score > 0:
				maxScore = testCase.Score
			case group.Score > 0:
				maxScore = plan.residual * weight / plan.residualWt
			default:
				if legacyWeight > 0 {
					maxScore = legacyPool * (groupWeight * weight) / legacyWeight
				}
			}
			snapshot.Cases[caseID] = scoreCaseMeta{
				GroupName:    group.Name,
				GroupOrdinal: group.Ordinal,
				MaxScore:     maxScore,
				InputText:    testCase.Input.Text,
				InputFileID:  testCase.Input.FileID,
				AnswerFileID: testCase.ExpectedOutput.FileID,
				InputBytes:   int64(len(testCase.Input.Text)),
				AnswerBytes:  int64(len(testCase.ExpectedOutput.Text)),
				AnswerText:   testCase.ExpectedOutput.Text,
			}
			meta := snapshot.Cases[caseID]
			if meta.InputFileID != uuid.Nil {
				meta.InputText = ""
			}
			if meta.AnswerFileID != uuid.Nil {
				meta.AnswerText = ""
			}
			snapshot.Cases[caseID] = meta
			plan.meta.CaseIDs = append(plan.meta.CaseIDs, caseID)
			plan.meta.MaxScore += maxScore
		}
		snapshot.Groups = append(snapshot.Groups, plan.meta)
		total += plan.meta.MaxScore
	}
	if deducted > 0 {
		snapshot.TotalMax = total
	}
	return snapshot
}

// previewOf clips a preview to the artifact preview budget.
func previewOf(content string) (string, bool) {
	if len(content) > artifactPreviewLimit {
		return content[:artifactPreviewLimit], true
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
				s.markDirty("artifact", parsed.String())
				return &Artifact{Preview: preview, Truncated: truncated, Bytes: object.Bytes, FileID: parsed}
			}
		}
	}
	fileID := uuid.New()
	if s.artifacts == nil {
		s.artifacts = map[uuid.UUID]storedArtifact{}
	}
	s.artifacts[fileID] = storedArtifact{Content: content, SubmissionID: submissionID}
	s.markDirty("artifact", fileID.String())
	return &Artifact{
		Preview: preview, Truncated: truncated,
		Bytes: int64(len(content)), FileID: fileID,
	}
}

// materializeArtifacts builds the per-type artifact subset for one case:
// input/answer texts come from the pinned snapshot; output/stderr/feed/
// checker output come from the worker's case report.  Test-data file
// references carry a preview read back from the object store (clipped to
// the preview budget); downloads of the full file keep the original
// testdata download policy — the artifact only anchors the file id.
func (s *Service) materializeArtifactsLocked(submissionID uuid.UUID, snapshot *scoreSnapshot, caseReport CaseResult) *Artifacts {
	if snapshot == nil {
		return nil
	}
	artifacts := &Artifacts{}
	put := func(target **Artifact, content string) {
		if stored := s.storeArtifactLocked(submissionID, content); stored != nil {
			*target = stored
		}
	}
	var fetchCtx context.Context
	var fetchCancel context.CancelFunc
	if s.objects != nil {
		fetchCtx, fetchCancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer fetchCancel()
	}
	putTestData := func(target **Artifact, id uuid.UUID, content string) {
		if id == uuid.Nil {
			// Legacy inline-text snapshots keep their own artifact copy.
			put(target, content)
			return
		}
		artifact := &Artifact{FileID: id}
		if s.objects != nil {
			if fetched, err := s.objects.Get(fetchCtx, id.String()); err == nil {
				artifact.Bytes = int64(len(fetched))
				artifact.Preview, artifact.Truncated = previewOf(fetched)
			}
		}
		*target = artifact
	}
	checkerMessage := caseReport.CheckerMessage
	if checkerMessage == "" {
		checkerMessage = caseReport.Message
	}
	switch snapshot.ProblemType {
	case "interactive":
		put(&artifacts.Feed, caseReport.Feed)
		put(&artifacts.Output, caseReport.Output)
		put(&artifacts.Stderr, caseReport.Stderr)
		put(&artifacts.CheckerOutput, checkerMessage)
	case "output_only":
		putTestData(&artifacts.Answer, snapshot.Cases[caseReport.CaseID].AnswerFileID, snapshot.Cases[caseReport.CaseID].AnswerText)
		put(&artifacts.Output, caseReport.Output)
		put(&artifacts.CheckerOutput, checkerMessage)
	default: // traditional
		meta := snapshot.Cases[caseReport.CaseID]
		putTestData(&artifacts.Input, meta.InputFileID, meta.InputText)
		put(&artifacts.Output, caseReport.Output)
		putTestData(&artifacts.Answer, meta.AnswerFileID, meta.AnswerText)
		put(&artifacts.Stderr, caseReport.Stderr)
		put(&artifacts.CheckerOutput, checkerMessage)
	}
	return artifacts
}

// aggregateSubtasks rolls case points up per group.  Worker case scores are
// percentages (0-100); casePoints carries the points they convert to under
// the pinned snapshot.  group_min is all-or-nothing: the subtask earns
// maxScore × the weakest case's percentage (0 unless every case passes).
func aggregateSubtasks(snapshot *scoreSnapshot, caseScores map[string]float64, caseVerdicts map[string]string) []SubtaskResult {
	if snapshot == nil {
		return nil
	}
	out := make([]SubtaskResult, 0, len(snapshot.Groups))
	for _, group := range snapshot.Groups {
		result := SubtaskResult{Name: group.Name, Ordinal: group.Ordinal, MaxScore: group.MaxScore, VerdictCode: "accepted"}
		minPercent := -1.0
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
			if verdict := caseVerdicts[caseID]; verdict != "" && verdict != "accepted" && result.VerdictCode == "accepted" {
				result.VerdictCode = verdict
			}
		}
		if group.ScoringType == "group_min" {
			result.Score = group.MaxScore * minPercent / 100
			if result.Score < 0 {
				result.Score = 0
			}
		}
		out = append(out, result)
	}
	// Dependency gating (before sum/group_min results are exposed): a group
	// only scores when every dependency group is fully accepted; gated groups
	// lose their accepted status so failures cascade transitively.  The
	// fixpoint loop handles dependency edges in any order.
	index := map[string]int{}
	for i, group := range snapshot.Groups {
		index[group.Name] = i
	}
	gated := make([]bool, len(out))
	for changed := true; changed; {
		changed = false
		for i, group := range snapshot.Groups {
			if gated[i] {
				continue
			}
			for _, dep := range group.DependencyNames {
				j, ok := index[dep]
				if !ok || gated[j] || out[j].VerdictCode != "accepted" {
					out[i].Score = 0
					out[i].VerdictCode = "dependency_failed"
					gated[i] = true
					changed = true
					break
				}
			}
		}
	}
	return out
}
