package problem

import (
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

var ErrDraftConflict = errors.New("testdata draft version conflict")

// DraftValidationError is a publish-gate rejection carrying a readable,
// field-locatable message for the editor UI.
type DraftValidationError struct {
	Message string
}

func (e *DraftValidationError) Error() string { return e.Message }

// DraftCase is one testcase of the working draft.  Assets are authored as
// {fileId} (this problem's testdata) or {text} (materialized on save);
// incomplete cases (empty assets) are legal draft states.  Score is the
// direct point value; 0 = unset (weight-derived scoring applies).
type DraftCase struct {
	Type           string  `json:"type"`
	Weight         float64 `json:"weight"`
	Score          float64 `json:"score,omitempty"`
	Input          Asset   `json:"input,omitempty"`
	ExpectedOutput Asset   `json:"expectedOutput,omitempty"`
}

// DraftGroup keeps the user's array order; ordinal mirrors the position.
// Score is the direct subtask score; when set, cases without their own
// score split it by weight.  ScoreWeight only applies when Score is unset.
type DraftGroup struct {
	Name        string  `json:"name"`
	Ordinal     int     `json:"ordinal"`
	ScoringType string  `json:"scoringType"`
	ScoreWeight float64 `json:"scoreWeight"`
	Score       float64 `json:"score,omitempty"`
	// DependencyGroupNames lists subtasks that must all be fully accepted
	// before this group scores.  Empty = no dependencies; every name must
	// exist in this revision, self-dependencies and cycles are rejected.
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

// DraftHistoryEntry is one immutable save; groups are never included.
type DraftHistoryEntry struct {
	Version     int       `json:"version"`
	TypeCode    string    `json:"typeCode"`
	SubtaskMode bool      `json:"subtaskMode"`
	Reason      string    `json:"reason,omitempty"`
	UpdatedAt   time.Time `json:"updatedAt"`
	UpdatedBy   uuid.UUID `json:"updatedBy"`
}

// DraftInput is the write shape for save/restore-and-publish.  Field types,
// asset ownership and permissions are always checked; completeness is not
// (that is the publish gate).
type DraftInput struct {
	ExpectedVersion int          `json:"expectedVersion"`
	TypeCode        string       `json:"typeCode"`
	SubtaskMode     bool         `json:"subtaskMode"`
	Groups          []DraftGroup `json:"groups"`
	Reason          string       `json:"reason"`
}

// storedDraft is one history entry (version = index+1).
type storedDraft struct {
	TypeCode    string
	SubtaskMode bool
	Groups      []DraftGroup
	Reason      string
	UpdatedAt   time.Time
	UpdatedBy   uuid.UUID
}

// PublishResult is the atomic save-and-publish outcome.
type PublishResult struct {
	Draft               TestdataDraft `json:"draft"`
	PublishedRevisionID uuid.UUID     `json:"publishedRevisionId"`
}

const draftCaseTypeMismatch = "all cases must use the page type %q (case %d of group %q is %q)"

// TestdataDraft returns the current working draft.  Requires edit rights;
// readability of the problem never grants draft access.
func (s *Service) TestdataDraft(actor uuid.UUID, slug string) (TestdataDraft, error) {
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
	history := p.draftHistory
	if len(history) > 0 {
		latest := history[len(history)-1]
		return storedDraftView(len(history), latest)
	}
	typeCode := p.Current().TypeCode
	groups := []DraftGroup{{
		Name: "default", Ordinal: 1, ScoringType: "sum", ScoreWeight: 100, Cases: []DraftCase{},
	}}
	subtaskMode := false
	if published, ok := s.latestPublishedTestdataLocked(p.ID); ok {
		groups = draftGroupsFromRevision(published)
		subtaskMode = len(published.Groups) > 1
	}
	return TestdataDraft{
		Version: 0, TypeCode: typeCode, SubtaskMode: subtaskMode,
		Groups: groups, UpdatedAt: p.UpdatedAt, UpdatedBy: p.OwnerID,
	}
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
	}
	return out
}

// SaveTestdataDraft validates field types/asset ownership, materializes
// inline text into new testdata files and appends one immutable history
// entry.  expectedVersion must equal the current version (len(history)).
func (s *Service) SaveTestdataDraft(actor uuid.UUID, slug string, input DraftInput) (TestdataDraft, error) {
	draft, _, err := s.saveDraftAppendLocked(actor, slug, input, nil)
	return draft, err
}

// saveDraftAppendLocked is the shared save path for save/restore/publish:
// normalize assets (IO via the test asset store) before taking the lock,
// then compare-and-append transactionally.  replace supplies the content for
// restores (history copy); nil means the request body is the content.
func (s *Service) saveDraftAppendLocked(actor uuid.UUID, slug string, input DraftInput, replace *storedDraft) (TestdataDraft, int, error) {
	if !validDraftReason(input.Reason) {
		return TestdataDraft{}, 0, ErrInvalidInput
	}
	var groups []DraftGroup
	switch {
	case replace != nil:
		groups = cloneDraftGroups(replace.Groups)
	default:
		normalized, err := s.normalizeDraftAssetsLocked(actor, strings.ToLower(strings.TrimSpace(slug)), input.TypeCode, input.Groups)
		if err != nil {
			return TestdataDraft{}, 0, err
		}
		groups = normalized
	}
	typeCode := input.TypeCode
	subtaskMode := input.SubtaskMode
	if replace != nil {
		typeCode = replace.TypeCode
		subtaskMode = replace.SubtaskMode
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return TestdataDraft{}, 0, ErrNotFound
	}
	if input.ExpectedVersion != len(p.draftHistory) {
		return TestdataDraft{}, len(p.draftHistory), ErrDraftConflict
	}
	entry := storedDraft{
		TypeCode: typeCode, SubtaskMode: subtaskMode, Groups: groups,
		Reason: strings.TrimSpace(input.Reason), UpdatedAt: time.Now().UTC(), UpdatedBy: actor,
	}
	p.draftHistory = append(p.draftHistory, entry)
	s.markDirty("problem", p.ID.String())
	return storedDraftView(len(p.draftHistory), entry), len(p.draftHistory), nil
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
			ScoringType: group.ScoringType, ScoreWeight: group.ScoreWeight,
			Score:                group.Score,
			DependencyGroupNames: append([]string(nil), group.DependencyGroupNames...),
		}
		for _, draftCase := range group.Cases {
			normalized := DraftCase{Type: draftCase.Type, Weight: draftCase.Weight, Score: draftCase.Score}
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

// TestdataDraftHistory lists entries from newest to oldest.
func (s *Service) TestdataDraftHistory(actor uuid.UUID, slug string) ([]DraftHistoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return nil, ErrNotFound
	}
	history := p.draftHistory
	out := make([]DraftHistoryEntry, 0, len(history))
	for i := len(history) - 1; i >= 0; i-- {
		entry := history[i]
		out = append(out, DraftHistoryEntry{
			Version: i + 1, TypeCode: entry.TypeCode, SubtaskMode: entry.SubtaskMode,
			Reason: entry.Reason, UpdatedAt: entry.UpdatedAt, UpdatedBy: entry.UpdatedBy,
		})
	}
	return out, nil
}

// RestoreTestdataDraft copies one history entry into a new current draft.
// Old records are never modified or deleted; nothing is published.
func (s *Service) RestoreTestdataDraft(actor uuid.UUID, slug string, version, expectedVersion int, reason string) (TestdataDraft, error) {
	if !validDraftReason(reason) || version < 1 {
		return TestdataDraft{}, ErrInvalidInput
	}
	s.mu.RLock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		s.mu.RUnlock()
		return TestdataDraft{}, ErrNotFound
	}
	if version > len(p.draftHistory) {
		s.mu.RUnlock()
		return TestdataDraft{}, ErrNotFound
	}
	source := p.draftHistory[version-1]
	s.mu.RUnlock()
	draft, _, err := s.saveDraftAppendLocked(actor, slug, DraftInput{
		ExpectedVersion: expectedVersion, Reason: reason,
	}, &source)
	return draft, err
}

// PublishTestdataDraft atomically validates the draft for completeness,
// appends the draft history, creates the immutable published testdata
// revision (and, on a type switch, the new problem revision) and makes it
// the current published data.  Any failure leaves everything untouched.
func (s *Service) PublishTestdataDraft(actor uuid.UUID, slug string, input DraftInput) (PublishResult, error) {
	if !validDraftReason(input.Reason) {
		return PublishResult{}, ErrInvalidInput
	}
	slug = strings.ToLower(strings.TrimSpace(slug))
	normalized, err := s.normalizeDraftAssetsLocked(actor, slug, input.TypeCode, input.Groups)
	if err != nil {
		return PublishResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return PublishResult{}, ErrNotFound
	}
	if input.ExpectedVersion != len(p.draftHistory) {
		return PublishResult{}, ErrDraftConflict
	}
	if err := s.validateDraftForPublishLocked(p, input.TypeCode, input.SubtaskMode, normalized); err != nil {
		return PublishResult{}, err
	}
	// Type switch: the judge config must already be valid for the target
	// type; a new problem revision carries it with the statement intact.
	problemRevision := p.Current()
	if input.TypeCode != problemRevision.TypeCode {
		if !s.validTypeLocked(input.TypeCode, problemRevision.TypeConfig) {
			return PublishResult{}, &DraftValidationError{Message: fmt.Sprintf("typeCode %q 与当前评测配置不匹配：需要先在题目设置中配置该题型的 checker/interactor 等执行配置", input.TypeCode)}
		}
		next := problemRevision
		next.ID = uuid.New()
		next.RevisionNo = len(p.revisions) + 1
		next.TypeCode = input.TypeCode
		next.TypeConfig = cloneMap(problemRevision.TypeConfig)
		next.CreatedBy = actor
		next.Reason = strings.TrimSpace(input.Reason)
		next.CreatedAt = time.Now().UTC()
		published := next.CreatedAt
		next.PublishedAt = &published
		next.State = StateActive
		next.Locales = cloneLocales(problemRevision.Locales)
		if _, err := s.commitRevisionLocked(p, next); err != nil {
			return PublishResult{}, err
		}
		problemRevision = next
	}
	// Draft history entry.
	entry := storedDraft{
		TypeCode: input.TypeCode, SubtaskMode: input.SubtaskMode, Groups: normalized,
		Reason: strings.TrimSpace(input.Reason), UpdatedAt: time.Now().UTC(), UpdatedBy: actor,
	}
	p.draftHistory = append(p.draftHistory, entry)
	s.markDirty("problem", p.ID.String())
	// Immutable published revision becomes the current testdata.
	revision := s.publishedRevisionFromDraftLocked(p, problemRevision.ID, input.SubtaskMode, normalized)
	s.testdata[revision.ID] = revision
	s.problemTestData[p.ID] = append(s.problemTestData[p.ID], revision.ID)
	s.markDirty("testdata", revision.ID.String())
	return PublishResult{Draft: storedDraftView(len(p.draftHistory), entry), PublishedRevisionID: revision.ID}, nil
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
			if group.ScoreWeight <= 0 && group.Score <= 0 {
				return fmt.Errorf("分组 %q 的分值必须为正数（score 或 scoreWeight 至少设置一项）", name)
			}
			if group.ScoringType != "sum" && group.ScoringType != "group_min" {
				return fmt.Errorf("分组 %q 的计分类型必须是 sum 或 group_min", name)
			}
		}
		if !validExplicitScore(group.Score) {
			return fmt.Errorf("分组 %q 的分值必须在 0 到 %g 之间", group.Name, maxExplicitScore)
		}
		explicitSum, allExplicit := 0.0, len(group.Cases) > 0
		for ci, draftCase := range group.Cases {
			caseCount++
			if draftCase.Type != typeCode {
				return &DraftValidationError{Message: fmt.Errorf(draftCaseTypeMismatch, typeCode, ci+1, group.Name, draftCase.Type).Error()}
			}
			if !validExplicitScore(draftCase.Score) {
				return fmt.Errorf("分组 %q 用例 #%d 的分值必须在 0 到 %g 之间", group.Name, ci+1, maxExplicitScore)
			}
			if draftCase.Score > 0 {
				explicitSum += draftCase.Score
			} else {
				allExplicit = false
				// Weight drives this case's score (group split or legacy
				// share), so it must be a usable positive number.
				if draftCase.Weight <= 0 {
					return fmt.Errorf("分组 %q 用例 #%d 的权重必须为正数", group.Name, ci+1)
				}
			}
			hasInput, hasAnswer := draftAssetPresent(draftCase.Input), draftAssetPresent(draftCase.ExpectedOutput)
			switch typeCode {
			case "traditional":
				if !hasInput || !hasAnswer {
					return fmt.Errorf("分组 %q 用例 #%d 需要 input 与 expectedOutput", group.Name, ci+1)
				}
			case "output_only":
				if hasInput || !hasAnswer {
					return fmt.Errorf("分组 %q 用例 #%d 只允许 expectedOutput", group.Name, ci+1)
				}
			}
		}
		if group.Score > 0 && allExplicit {
			if diff := explicitSum - group.Score; diff > scoreEpsilon || diff < -scoreEpsilon {
				return fmt.Errorf("分组 %q 的分值 (%g) 与用例分值之和 (%g) 不一致", group.Name, group.Score, explicitSum)
			}
		}
		if group.Score > 0 && !allExplicit && explicitSum > group.Score+scoreEpsilon {
			return fmt.Errorf("分组 %q 的用例分值之和 (%g) 超过了分组分值 (%g)", group.Name, explicitSum, group.Score)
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
		weight := group.ScoreWeight
		if weight <= 0 && group.Score <= 0 {
			weight = 100
		}
		stored := Group{
			ID: groupIDs[gi], TestdataID: revision.ID, Name: group.Name,
			Ordinal: gi + 1, ScoreWeight: weight, ScoringType: effective,
			Score: group.Score,
		}
		if subtaskMode {
			stored.DependencyGroupIDs = dependencyIDs(group.DependencyGroupNames)
		}
		for ci, draftCase := range group.Cases {
			caseWeight := draftCase.Weight
			if caseWeight <= 0 {
				caseWeight = 1
			}
			stored.Cases = append(stored.Cases, Case{
				ID: uuid.New(), TestdataID: revision.ID, GroupID: stored.ID, Ordinal: ci + 1,
				Type: draftCase.Type, Input: draftCase.Input, ExpectedOutput: draftCase.ExpectedOutput,
				Weight: caseWeight, Score: draftCase.Score,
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
			Name: group.Name, Ordinal: gi + 1, ScoreWeight: group.ScoreWeight,
			Score: group.Score,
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
				Type: testCase.Type, Weight: testCase.Weight, Score: testCase.Score,
				Input: testCase.Input, ExpectedOutput: testCase.ExpectedOutput,
			})
		}
		groups = append(groups, draft)
	}
	return groups
}

func (s *Service) latestPublishedTestdataLocked(problemID uuid.UUID) (TestDataRevision, bool) {
	ids := s.problemTestData[problemID]
	for i := len(ids) - 1; i >= 0; i-- {
		if revision, ok := s.testdata[ids[i]]; ok && revision.PublishedAt != nil {
			return revision, true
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
func validateDraftGroupDependencies(groups []DraftGroup) error {
	index := map[string]int{}
	for i, group := range groups {
		name := strings.TrimSpace(group.Name)
		if name != "" {
			index[name] = i
		}
	}
	dependencies := make([][]int, len(groups))
	for i, group := range groups {
		seen := map[string]bool{}
		for _, raw := range group.DependencyGroupNames {
			name := strings.TrimSpace(raw)
			if name == "" {
				continue
			}
			target, ok := index[name]
			if !ok {
				return &DraftValidationError{Message: fmt.Sprintf("分组 %q 依赖了不存在的分组 %q", group.Name, name)}
			}
			if target == i {
				return &DraftValidationError{Message: fmt.Sprintf("分组 %q 不能依赖自身", name)}
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			dependencies[i] = append(dependencies[i], target)
		}
	}
	// Cycle detection: DFS with visit states (0=unseen, 1=in-stack, 2=done).
	const (
		unseen  = 0
		inStack = 1
		done    = 2
	)
	state := make([]int, len(groups))
	var visit func(int) bool
	visit = func(node int) bool {
		state[node] = inStack
		for _, next := range dependencies[node] {
			switch state[next] {
			case inStack:
				return false
			case unseen:
				if !visit(next) {
					return false
				}
			}
		}
		state[node] = done
		return true
	}
	for i := range groups {
		if state[i] == unseen && !visit(i) {
			return &DraftValidationError{Message: "分组依赖存在循环（A→B→A）"}
		}
	}
	return nil
}

func validDraftReason(reason string) bool {
	trimmed := strings.TrimSpace(reason)
	return trimmed != "" && len(trimmed) <= 2048
}
