package problem

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// Testdata draft workspace
//
// The testdata editor works on a single per-problem draft with an immutable,
// monotonically versioned history.  version 0 is a synthetic view seeded
// from the currently published testdata (or defaults); the first write
// appends history entry 1.  Every save/restore/publish appends one entry;
// nothing ever mutates or deletes history.  Publishing validates the draft
// for completeness, materializes assets, appends the draft history and the
// immutable published revision — plus, on a type switch, the new problem
// revision — in one in-memory transaction under the service write lock.

var ErrRevisionConflict = errors.New("problem revision conflict")

// DraftValidationError is a publish-gate rejection carrying a readable,
// field-locatable message for the editor UI.
type DraftValidationError struct {
	Message string
}

func (e *DraftValidationError) Error() string { return e.Message }

// DraftCase is one testcase of the working draft.  Assets are authored as
// {fileId} (this problem's testdata) or {text} (materialized on save);
// incomplete cases (empty assets) are legal draft states.  时间/内存/分数
// 全部记录在组上，测试点不携带。
type DraftCase struct {
	Config         map[string]any `json:"config,omitempty"`
	Type           string         `json:"type"`
	Input          Asset          `json:"input,omitempty"`
	ExpectedOutput Asset          `json:"expectedOutput,omitempty"`
}

// DraftGroup keeps the user's array order; ordinal mirrors the position.
// Score 是该 subtask 的总分：Sum 组平均分摊；Min 组整组取此分。
// 组级时空（0/缺省 = 继承题目修订）。
type DraftGroup struct {
	Name          string  `json:"name"`
	Ordinal       int     `json:"ordinal"`
	ScoringType   string  `json:"scoringType"`
	Score         float64 `json:"score"`
	TimeLimitMS   int     `json:"timeLimitMs,omitempty"`
	MemoryLimitKB int     `json:"memoryLimitKb,omitempty"`
	// DependencyGroupNames lists subtasks that must all be fully accepted
	// before this group scores.  Empty = no dependencies; every name must
	// exist in this revision.  Cycles are legal: the dependency graph is
	// condensed into SCCs — one failed member fails the whole component
	// and everything downstream of it.
	DependencyGroupNames []string    `json:"dependencyGroupNames,omitempty"`
	Cases                []DraftCase `json:"cases"`
}

// TestdataDraft is the draft snapshot served to the editor.
type TestdataDraft struct {
	Version     int          `json:"version"`
	TypeCode    string       `json:"typeCode"`
	SubtaskMode bool         `json:"subtaskMode"`
	Groups      []DraftGroup `json:"groups"`
	Reason      string       `json:"reason,omitempty"`
	UpdatedAt   time.Time    `json:"updatedAt"`
	UpdatedBy   uuid.UUID    `json:"updatedBy"`
}

// storedDraft is one history entry (version = index+1).
type storedDraft struct {
	TypeCode    string       `json:"typeCode"`
	SubtaskMode bool         `json:"subtaskMode"`
	Groups      []DraftGroup `json:"groups"`
	Reason      string       `json:"reason"`
	UpdatedAt   time.Time    `json:"updatedAt"`
	UpdatedBy   uuid.UUID    `json:"updatedBy"`
}

const draftCaseTypeMismatch = "all cases must use the page type %q (case %d of group %q is %q)"

// TestdataDraft returns the current working draft.  Requires edit rights;
// readability of the problem never grants draft access.
func (s *Service) TestdataDraft(actor uuid.UUID, slug string) (TestdataDraft, error) {
	if s.db != nil {
		var dbResult0 TestdataDraft
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "TestdataDraft", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.TestdataDraft(actor, slug)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return TestdataDraft{}, ErrNotFound
	}
	return s.draftViewLocked(p), nil
}

// draftViewLocked builds the served snapshot: the latest history entry, or
// the synthetic version-0 view seeded from the published testdata/defaults.
func (s *Service) draftViewLocked(p *storedProblem) TestdataDraft {
	current := p.Current()
	if current.TestdataID != uuid.Nil {
		if draft, ok := s.draftComponents[current.TestdataID]; ok {
			return storedDraftView(current.RevisionNo, draft)
		}
		if len(p.draftHistory) > 0 {
			return storedDraftView(current.RevisionNo, p.draftHistory[len(p.draftHistory)-1])
		}
	}
	return TestdataDraft{Version: current.RevisionNo, TypeCode: current.TypeCode, Groups: []DraftGroup{{Name: "default", Ordinal: 1, ScoringType: "sum", Score: 100, Cases: []DraftCase{}}}, UpdatedAt: p.UpdatedAt, UpdatedBy: p.OwnerID}
}

func storedDraftView(version int, draft storedDraft) TestdataDraft {
	return TestdataDraft{
		Version: version, TypeCode: draft.TypeCode, SubtaskMode: draft.SubtaskMode,
		Groups: cloneDraftGroups(draft.Groups), Reason: draft.Reason,
		UpdatedAt: draft.UpdatedAt, UpdatedBy: draft.UpdatedBy,
	}
}

func cloneDraftGroups(in []DraftGroup) []DraftGroup {
	out := make([]DraftGroup, len(in))
	copy(out, in)
	for i := range in {
		out[i].Cases = append([]DraftCase(nil), in[i].Cases...)
		for j := range out[i].Cases {
			out[i].Cases[j].Config = cloneMap(out[i].Cases[j].Config)
		}
	}
	return out
}

// normalizeDraftAssets validates draft shape and materializes {text} assets
// into fresh problem-bound testdata files ({fileId} assets are validated for
// category/slug ownership).  Incomplete cases are preserved verbatim.
func (s *Service) normalizeDraftAssetsLocked(actor uuid.UUID, slug, typeCode string, groups []DraftGroup) ([]DraftGroup, error) {
	if typeCode != "" && !s.typeExists(typeCode) {
		return nil, ErrInvalidInput
	}
	if err := validateDraftGroupDependencies(groups); err != nil {
		return nil, err
	}
	out := make([]DraftGroup, len(groups))
	for gi, group := range groups {
		out[gi] = DraftGroup{
			Name: group.Name, Ordinal: group.Ordinal,
			ScoringType: group.ScoringType, Score: group.Score,
			TimeLimitMS: group.TimeLimitMS, MemoryLimitKB: group.MemoryLimitKB,
			DependencyGroupNames: append([]string(nil), group.DependencyGroupNames...),
		}
		for _, draftCase := range group.Cases {
			if err := validateCaseConfig(draftCase.Config); err != nil {
				return nil, err
			}
			normalized := DraftCase{Type: draftCase.Type, Config: cloneMap(draftCase.Config)}
			for _, slot := range []*Asset{&draftCase.Input, &draftCase.ExpectedOutput} {
				asset := *slot
				if asset.FileID == uuid.Nil && strings.TrimSpace(asset.Text) == "" {
					continue // legal incomplete state
				}
				if s.testAssetStore == nil {
					continue
				}
				stored, err := s.testAssetStore(actor, slug, asset)
				if err != nil {
					return nil, err
				}
				*slot = stored
			}
			normalized.Input, normalized.ExpectedOutput = draftCase.Input, draftCase.ExpectedOutput
			out[gi].Cases = append(out[gi].Cases, normalized)
		}
	}
	return out, nil
}

// typeExists reports whether the code is a known, enabled problem type.
func (s *Service) typeExists(code string) bool {
	definition, ok := s.types[code]
	return ok && definition.IsEnabled
}

// scoreEpsilon tolerates float accumulation when comparing score sums.
const scoreEpsilon = 1e-6

// maxExplicitScore caps direct score values on groups and cases.
const maxExplicitScore = 10000.0

func validExplicitScore(score float64) bool {
	return score == 0 || (score > 0 && score <= maxExplicitScore)
}

// validateDraftForPublishLocked enforces the completeness gate: useful cases,
// the page type everywhere, per-type asset requirements, positive weights
// where weights drive the score, direct scores within range and consistent
// with their group, and — in subtask mode — named groups with valid scoring
// types.
func (s *Service) validateDraftForPublishLocked(p *storedProblem, typeCode string, subtaskMode bool, groups []DraftGroup) error {
	if !s.typeExists(typeCode) {
		return &DraftValidationError{Message: fmt.Sprintf("unknown typeCode %q", typeCode)}
	}
	if !subtaskMode && len(groups) != 1 {
		return &DraftValidationError{Message: "非 Subtask 模式必须恰好一个分组"}
	}
	if err := validateDraftGroupDependencies(groups); err != nil {
		return err
	}
	caseCount := 0
	seenNames := map[string]bool{}
	for gi, group := range groups {
		if subtaskMode {
			name := strings.TrimSpace(group.Name)
			if name == "" {
				return fmt.Errorf("分组 #%d 缺少名称", gi+1)
			}
			if seenNames[name] {
				return fmt.Errorf("分组名 %q 重复", name)
			}
			seenNames[name] = true
			if group.ScoringType != "sum" && group.ScoringType != "group_min" {
				return fmt.Errorf("分组 %q 的计分类型必须是 sum 或 group_min", name)
			}
		}
		if group.Score <= 0 || !validExplicitScore(group.Score) {
			return fmt.Errorf("分组 %q 的分值必须是 0 到 %g 之间的正数", group.Name, maxExplicitScore)
		}
		if !validCaseLimits(group.TimeLimitMS, group.MemoryLimitKB) {
			return fmt.Errorf("分组 %q 的时空限制超范围（时间至少 100ms、内存 1024-8388608KB，留空表示继承题目级）", group.Name)
		}
		for ci, draftCase := range group.Cases {
			if err := validateCaseConfig(draftCase.Config); err != nil {
				return err
			}
			caseCount++
			if draftCase.Type != typeCode {
				return &DraftValidationError{Message: fmt.Errorf(draftCaseTypeMismatch, typeCode, ci+1, group.Name, draftCase.Type).Error()}
			}
			hasInput, hasAnswer := draftAssetPresent(draftCase.Input), draftAssetPresent(draftCase.ExpectedOutput)
			switch typeCode {
			case "traditional":
				if !hasInput || !hasAnswer {
					return fmt.Errorf("分组 %q 用例 #%d 需要 input 与 expectedOutput", group.Name, ci+1)
				}
			case "output_only":
				if !hasAnswer {
					return fmt.Errorf("分组 %q 用例 #%d 需要 expectedOutput", group.Name, ci+1)
				}
			}
		}
	}
	if caseCount == 0 {
		return &DraftValidationError{Message: "发布需要至少一个测试点"}
	}
	return nil
}

// publishedRevisionFromDraftLocked maps the draft groups onto the immutable
// TestDataRevision shape (ids minted here; ordinals mirror array order).
func (s *Service) publishedRevisionFromDraftLocked(p *storedProblem, problemRevisionID uuid.UUID, subtaskMode bool, groups []DraftGroup) TestDataRevision {
	revision := TestDataRevision{
		ID: uuid.New(), ProblemID: p.ID, ProblemRevisionID: problemRevisionID,
		RevisionNo: len(s.problemTestData[p.ID]) + 1, CreatedBy: p.OwnerID,
		CreatedAt: time.Now().UTC(),
	}
	now := revision.CreatedAt
	revision.PublishedAt = &now
	groupIDs := make([]uuid.UUID, len(groups))
	for i := range groups {
		groupIDs[i] = uuid.New()
	}
	nameToID := map[string]uuid.UUID{}
	for i, group := range groups {
		if name := strings.TrimSpace(group.Name); name != "" {
			nameToID[name] = groupIDs[i]
		}
	}
	dependencyIDs := func(names []string) []uuid.UUID {
		ids := make([]uuid.UUID, 0, len(names))
		for _, name := range names {
			if id, ok := nameToID[strings.TrimSpace(name)]; ok {
				ids = append(ids, id)
			}
		}
		return ids
	}
	for gi, group := range groups {
		effective := group.ScoringType
		if !subtaskMode {
			effective = "sum"
		} else if effective != "group_min" {
			effective = "sum"
		}
		stored := Group{
			ID: groupIDs[gi], TestdataID: revision.ID, Name: group.Name,
			Ordinal: gi + 1, ScoringType: effective, Score: group.Score,
			TimeLimitMS: group.TimeLimitMS, MemoryLimitKB: group.MemoryLimitKB,
		}
		if subtaskMode {
			stored.DependencyGroupIDs = dependencyIDs(group.DependencyGroupNames)
		}
		for ci, draftCase := range group.Cases {
			stored.Cases = append(stored.Cases, Case{
				ID: uuid.New(), TestdataID: revision.ID, GroupID: stored.ID, Ordinal: ci + 1,
				Type: draftCase.Type, Input: draftCase.Input, ExpectedOutput: draftCase.ExpectedOutput, Config: cloneMap(draftCase.Config),
			})
		}
		revision.Groups = append(revision.Groups, stored)
	}
	return revision
}

// draftGroupsFromRevision seeds the version-0 view from published data.
func draftGroupsFromRevision(revision TestDataRevision) []DraftGroup {
	idsToName := map[uuid.UUID]string{}
	for _, group := range revision.Groups {
		idsToName[group.ID] = group.Name
	}
	groups := make([]DraftGroup, 0, len(revision.Groups))
	for gi, group := range revision.Groups {
		draft := DraftGroup{
			Name: group.Name, Ordinal: gi + 1, Score: group.Score,
			TimeLimitMS: group.TimeLimitMS, MemoryLimitKB: group.MemoryLimitKB,
		}
		if group.ScoringType == "group_min" {
			draft.ScoringType = "group_min"
		} else {
			draft.ScoringType = "sum"
		}
		for _, id := range group.DependencyGroupIDs {
			if name, ok := idsToName[id]; ok {
				draft.DependencyGroupNames = append(draft.DependencyGroupNames, name)
			}
		}
		for _, testCase := range group.Cases {
			draft.Cases = append(draft.Cases, DraftCase{
				Type: testCase.Type, Config: cloneMap(testCase.Config),
				Input: testCase.Input, ExpectedOutput: testCase.ExpectedOutput,
			})
		}
		groups = append(groups, draft)
	}
	return groups
}

func (s *Service) latestPublishedTestdataLocked(problemID uuid.UUID) (TestDataRevision, bool) {
	p := s.problems[problemID]
	if p == nil || p.PublishedRevisionID == uuid.Nil {
		return TestDataRevision{}, false
	}
	for _, r := range p.revisions {
		if r.ID == p.PublishedRevisionID {
			data, ok := s.testdata[r.TestdataID]
			// Components may be shared by several whole-problem publications.
			// The publication identity comes from the selected head, not from
			// the original materialization of an immutable dataset component.
			if ok {
				data.ProblemRevisionID = r.ID
			}
			return data, ok
		}
	}
	return TestDataRevision{}, false
}

// draftAssetPresent reports a complete case asset ({fileId} after
// materialization, or inline text when no asset store is attached).
func draftAssetPresent(asset Asset) bool {
	return asset.FileID != uuid.Nil || strings.TrimSpace(asset.Text) != ""
}

// validateDraftGroupDependencies enforces the multi-dependency contract:
// every referenced name must exist in the same revision, self-dependencies
// and dependency cycles are rejected.  Blank names are ignored (empty
// array = no dependencies).
// validateDraftGroupDependencies 只校验引用存在与去重；循环依赖是合法的
// ——计分侧把依赖图缩点成强连通分量（SCC），分量内一点挂掉整环挂掉、
// 环外下游随之挂掉（见 judge/scoring.go 的聚合）。
func validateDraftGroupDependencies(groups []DraftGroup) error {
	for _, group := range groups {
		seen := map[string]bool{}
		for _, raw := range group.DependencyGroupNames {
			name := strings.TrimSpace(raw)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			found := false
			for _, other := range groups {
				if strings.TrimSpace(other.Name) == name {
					found = true
					break
				}
			}
			if !found {
				return &DraftValidationError{Message: fmt.Sprintf("分组 %q 依赖了不存在的分组 %q", group.Name, name)}
			}
		}
	}
	return nil
}

// validCaseLimits mirrors the problem-revision ranges; zero means inherit.
func validCaseLimits(timeLimitMS, memoryLimitKB int) bool {
	if timeLimitMS != 0 && (timeLimitMS < 100 || timeLimitMS > MaxTimeLimitMS) {
		return false
	}
	if memoryLimitKB != 0 && (memoryLimitKB < 1024 || memoryLimitKB > 8388608) {
		return false
	}
	return true
}

// FileReference describes one usage of a file by the testdata: where the
// asset slot lives (draft or a published revision, group, case ordinal,
// input/answer role).  A file may be referenced many times.
type FileReference struct {
	Source string `json:"source"` // "draft" | "published" | "revision"
	Group  string `json:"group"`
	CaseNo int    `json:"caseNo"` // 1-based within the group
	Role   string `json:"role"`   // "input" | "answer" | "asset"
}

// FileReferences includes current drafts, published testdata and immutable
// statement/judge revisions. A batch scans each source once, not once per file.
func (s *Service) FileReferences(actor uuid.UUID, slug string, fileID uuid.UUID) ([]FileReference, error) {
	refs, err := s.fileReferences(actor, slug, []uuid.UUID{fileID}, PermissionView)
	return refs[fileID], err
}

// EditableFileReferences rechecks edit permission while the deletion holds the
// business-write lock. This keeps permission/reference checks ahead of hiding.
func (s *Service) EditableFileReferences(actor uuid.UUID, slug string, ids []uuid.UUID) (map[uuid.UUID][]FileReference, error) {
	return s.fileReferences(actor, slug, ids, PermissionEdit)
}

func (s *Service) fileReferences(actor uuid.UUID, slug string, ids []uuid.UUID, permission Permission) (map[uuid.UUID][]FileReference, error) {
	if s.db != nil {
		var result map[uuid.UUID][]FileReference
		err := s.runDatabase(slug, actor, false, "FileReferences", "", func(rows *Service) error {
			var err error
			result, err = rows.fileReferences(actor, slug, ids, permission)
			return err
		})
		return result, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(strings.ToLower(strings.TrimSpace(slug)))
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, permission) {
		return nil, ErrNotFound
	}
	selected := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	refs := map[uuid.UUID][]FileReference{}
	slot := func(source, group string, caseNo int, role string, id uuid.UUID) {
		if selected[id] {
			refs[id] = append(refs[id], FileReference{Source: source, Group: group, CaseNo: caseNo, Role: role})
		}
	}
	if n := len(p.draftHistory); n > 0 {
		for _, group := range p.draftHistory[n-1].Groups {
			for ci, c := range group.Cases {
				slot("draft", group.Name, ci+1, "input", c.Input.FileID)
				slot("draft", group.Name, ci+1, "answer", c.ExpectedOutput.FileID)
			}
		}
	}
	for _, revisionID := range s.problemTestData[p.ID] {
		revision, ok := s.testdata[revisionID]
		if !ok {
			continue
		}
		for _, group := range revision.Groups {
			for ci, c := range group.Cases {
				slot("published", group.Name, ci+1, "input", c.Input.FileID)
				slot("published", group.Name, ci+1, "answer", c.ExpectedOutput.FileID)
			}
		}
	}
	// Code fragments, headers and PDF statements also need their immutable files.
	for _, revision := range p.revisions {
		var walk func(any)
		walk = func(value any) {
			switch v := value.(type) {
			case map[string]any:
				for key, child := range v {
					if key == "fileId" || key == "pdfFileId" {
						if text, ok := child.(string); ok {
							if id, err := uuid.Parse(text); err == nil {
								slot("revision", fmt.Sprintf("v%d", revision.RevisionNo), 0, "asset", id)
							}
						}
					}
					walk(child)
				}
			case []any:
				for _, child := range v {
					walk(child)
				}
			}
		}
		raw, err := json.Marshal(struct {
			Config   map[string]any     `json:"config"`
			Branches []LocalizedContent `json:"branches"`
		}{revision.TypeConfig, revision.Branches})
		if err != nil {
			return nil, err
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		walk(value)
	}
	return refs, nil
}

func validateCaseConfig(config map[string]any) error {
	if value, exists := config["submissionFile"]; exists {
		name, ok := value.(string)
		if !ok || !ValidSubmissionFileName(name) {
			return fmt.Errorf("submissionFile must be a plain filename (letters, digits, ._-; at most 128 bytes)")
		}
	}
	if value, exists := config["recordInteraction"]; exists {
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("recordInteraction must be a boolean")
		}
	}
	return nil
}
