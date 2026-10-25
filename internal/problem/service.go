package problem

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"hsoj/internal/domain"
)

var (
	ErrNotFound               = errors.New("not found")
	ErrUnauthorized           = errors.New("unauthorized")
	ErrInvalidInput           = errors.New("invalid input")
	ErrSlugExists             = errors.New("slug already exists")
	ErrRemoteBank             = errors.New("remote problem bank is not implemented")
	ErrInvalidCurrentRevision = errors.New("problem current revision is invalid")
)

type BankKind string

const (
	BankKindLocal  BankKind = "local"
	BankKindRemote BankKind = "remote"
)

type Visibility string

const (
	VisibilityPublic   Visibility = "public"
	VisibilityUnlisted Visibility = "unlisted"
	VisibilityPrivate  Visibility = "private"
	VisibilityArchived Visibility = "archived"
)

type State string

const (
	StateDraft     State = "draft"
	StateActive    State = "active"
	StateRetracted State = "retracted"
)

type Bank struct {
	ID          uuid.UUID      `json:"id"`
	Slug        string         `json:"slug"`
	DisplayName string         `json:"displayName"`
	Kind        BankKind       `json:"kind"`
	Adapter     string         `json:"adapter,omitempty"`
	Endpoint    string         `json:"endpoint,omitempty"`
	IsPrimary   bool           `json:"isPrimary"`
	IsEnabled   bool           `json:"isEnabled"`
	Config      map[string]any `json:"config,omitempty"`
	CreatedAt   time.Time      `json:"createdAt"`
	UpdatedAt   time.Time      `json:"updatedAt"`
}

type BankInput struct {
	Slug        string         `json:"slug"`
	DisplayName string         `json:"displayName"`
	Kind        BankKind       `json:"kind"`
	Adapter     string         `json:"adapter,omitempty"`
	Endpoint    string         `json:"endpoint,omitempty"`
	IsEnabled   *bool          `json:"isEnabled,omitempty"`
	Config      map[string]any `json:"config,omitempty"`
}

type TypeDefinition struct {
	Code                string         `json:"code"`
	DisplayName         string         `json:"displayName"`
	ExecutorKind        string         `json:"executorKind"`
	ConfigurationSchema map[string]any `json:"configurationSchema"`
	IsEnabled           bool           `json:"isEnabled"`
}

// LocalizedContent 是题面的一个「分支」：自定义命名的题面版本（如
// Default-中文、AI-中译英-20260930、PDF 版）。Branch 为分支名（唯一键，
// 自由文本）；Language 为可选的语言提示（zh-CN/en-US），供 AI 翻译定向
// 与列表标题协商使用，不参与展示。
type LocalizedContent struct {
	StatementMode string             `json:"statementMode,omitempty"`
	PDFFileID     *uuid.UUID         `json:"pdfFileId,omitempty"`
	Samples       []StatementSample  `json:"samples,omitempty"`
	Constraints   string             `json:"constraints,omitempty"`
	Sections      []StatementSection `json:"sections,omitempty"`

	Branch     string `json:"branch"`
	Language   string `json:"language,omitempty"`
	Title      string `json:"title"`
	Statement  string `json:"statement,omitempty"`
	InputSpec  string `json:"inputSpec,omitempty"`
	OutputSpec string `json:"outputSpec,omitempty"`
}

type Revision struct {
	ID            uuid.UUID          `json:"id"`
	ProblemID     uuid.UUID          `json:"problemId"`
	RevisionNo    int                `json:"revisionNo"`
	Visibility    Visibility         `json:"visibility"`
	TypeCode      string             `json:"typeCode"`
	TypeConfig    map[string]any     `json:"typeConfig"`
	TimeLimitMS   int                `json:"timeLimitMs"`
	MemoryLimitKB int                `json:"memoryLimitKb"`
	Branches      []LocalizedContent `json:"branches"`
	CreatedBy     uuid.UUID          `json:"createdBy"`
	Reason        string             `json:"reason,omitempty"`
	CreatedAt     time.Time          `json:"createdAt"`
	PublishedAt   *time.Time         `json:"publishedAt,omitempty"`
	State         State              `json:"state"`
	metadata      *revisionMetadata
}

type Problem struct {
	ID                uuid.UUID `json:"id"`
	BankID            uuid.UUID `json:"bankId"`
	DomainID          uuid.UUID `json:"domainId"`
	IsGloballyExposed bool      `json:"isGloballyExposed"`

	Slug              string    `json:"slug"`
	OwnerID           uuid.UUID `json:"ownerId"`
	CurrentRevisionID uuid.UUID `json:"currentRevisionId"`
	// Draft metadata, snapshotted privately alongside each revision. Tags
	// serialize explicitly (possibly empty) so clients can distinguish
	// "no tags" from an old build.  MetaUpdatedBy records the operating
	// user. Reader views use the last published metadata snapshot.
	Tags          []string   `json:"tags"`
	Difficulty    Difficulty `json:"difficulty,omitempty"`
	MetaUpdatedBy uuid.UUID  `json:"metaUpdatedBy,omitempty"`
	MetaUpdatedAt time.Time  `json:"metaUpdatedAt,omitempty"`
	// Languages pins the exact executors the problem accepts, each with
	// optional compile options and a starter template (templates are
	// served on the detail view; list summaries strip them).
	Languages []ProblemLanguage `json:"languages,omitempty"`
	// Stats and the caller's solve state are filled by the API layer.
	Stats     *ProblemStats `json:"stats,omitempty"`
	MyStatus  string        `json:"myStatus,omitempty"`
	CreatedAt time.Time     `json:"createdAt"`
	UpdatedAt time.Time     `json:"updatedAt"`
	DeletedAt *time.Time    `json:"deletedAt,omitempty"`
}

// ProblemStats aggregates judged submissions; the judge service supplies
// the numbers (materialized at read time).
type ProblemStats struct {
	SubmissionCount int64 `json:"submissionCount"`
	AcceptedCount   int64 `json:"acceptedCount"`
}

type ProblemSummary struct {
	Problem
	Bank            Bank     `json:"bank"`
	CurrentRevision Revision `json:"currentRevision"`
}

type ProblemDetail struct {
	SubmissionFiles []string `json:"submissionFiles,omitempty"`
	ProblemSummary
	Revisions   []Revision          `json:"revisions"`
	Grants      []Grant             `json:"grants"`
	Permissions *ProblemPermissions `json:"permissions,omitempty"`
}

type ProblemPermissions struct {
	Edit              bool `json:"edit"`
	AssignPermissions bool `json:"assignPermissions"`
}

type IntegrityIssue struct {
	ProblemID         uuid.UUID `json:"problemId"`
	Slug              string    `json:"slug"`
	CurrentRevisionID uuid.UUID `json:"currentRevisionId"`
	Reason            string    `json:"reason"`
}

type ProblemInput struct {
	StatementMode string             `json:"statementMode,omitempty"`
	PDFFileID     *uuid.UUID         `json:"pdfFileId,omitempty"`
	Samples       []StatementSample  `json:"samples,omitempty"`
	Constraints   string             `json:"constraints,omitempty"`
	Sections      []StatementSection `json:"sections,omitempty"`

	Branches      []LocalizedContent `json:"branches,omitempty"`
	Slug          string             `json:"slug"`
	BankID        *uuid.UUID         `json:"bankId,omitempty"`
	DomainID      uuid.UUID          `json:"domainId,omitempty"`
	Branch        string             `json:"branch,omitempty"`
	Title         string             `json:"title,omitempty"`
	Statement     string             `json:"statement,omitempty"`
	InputSpec     string             `json:"inputSpec,omitempty"`
	OutputSpec    string             `json:"outputSpec,omitempty"`
	TypeCode      string             `json:"typeCode"`
	TypeConfig    map[string]any     `json:"typeConfig,omitempty"`
	Visibility    Visibility         `json:"visibility"`
	Tags          []string           `json:"tags,omitempty"`
	Difficulty    *Difficulty        `json:"difficulty,omitempty"`
	Languages     []ProblemLanguage  `json:"languages,omitempty"`
	TimeLimitMS   int                `json:"timeLimitMs"`
	MemoryLimitKB int                `json:"memoryLimitKb"`
	Reason        string             `json:"reason,omitempty"`
}

type ProblemUpdate struct {
	Visibility    *Visibility         `json:"visibility,omitempty"`
	TypeCode      *string             `json:"typeCode,omitempty"`
	TypeConfig    *map[string]any     `json:"typeConfig,omitempty"`
	TimeLimitMS   *int                `json:"timeLimitMs,omitempty"`
	MemoryLimitKB *int                `json:"memoryLimitKb,omitempty"`
	Branches      *[]LocalizedContent `json:"branches,omitempty"`
	Reason        string              `json:"reason,omitempty"`
}

type Asset struct {
	Text   string    `json:"text,omitempty"`
	FileID uuid.UUID `json:"fileId,omitempty"`
}

func (a Asset) present() bool { return strings.TrimSpace(a.Text) != "" || a.FileID != uuid.Nil }

type Case struct {
	ID             uuid.UUID `json:"id"`
	TestdataID     uuid.UUID `json:"testdataRevisionId"`
	GroupID        uuid.UUID `json:"groupId"`
	Ordinal        int       `json:"ordinal"`
	Type           string    `json:"type"`
	Input          Asset     `json:"input,omitempty"`
	ExpectedOutput Asset     `json:"expectedOutput,omitempty"`
	// 时间/内存/分数全部以组为单位记录；测试点不再携带这些字段。
	Config map[string]any `json:"config,omitempty"`
}

type Group struct {
	ID         uuid.UUID `json:"id"`
	TestdataID uuid.UUID `json:"testdataRevisionId"`
	Name       string    `json:"name"`
	Ordinal    int       `json:"ordinal"`
	// Score 是该 subtask 的总分：Sum 组平均分摊到每个测试点；
	// Min 组整组取此分。
	Score float64 `json:"score"`
	// 组级时空（0/缺省 = 继承题目修订；测试点不再单独记录）。
	TimeLimitMS   int `json:"timeLimitMs,omitempty"`
	MemoryLimitKB int `json:"memoryLimitKb,omitempty"`
	// ScoringType aggregates case scores into the subtask score: sum adds
	// every case, group_min is all-or-nothing (maxScore × the weakest
	// case's percentage — 0 unless every case passes).  Empty defaults
	// to sum.
	ScoringType string `json:"scoringType,omitempty"`
	// DependencyGroupIDs lists the subtasks that must all be fully accepted
	// before this group scores (SCC-condensed at aggregation time).
	DependencyGroupIDs []uuid.UUID    `json:"dependencyGroupIds,omitempty"`
	CheckerConfig      map[string]any `json:"checkerConfig,omitempty"`
	Cases              []Case         `json:"cases"`
}

type TestDataRevision struct {
	ID                uuid.UUID  `json:"id"`
	ProblemID         uuid.UUID  `json:"problemId"`
	ProblemRevisionID uuid.UUID  `json:"problemRevisionId"`
	RevisionNo        int        `json:"revisionNo"`
	SourceRevisionID  uuid.UUID  `json:"sourceRevisionId,omitempty"`
	CreatedBy         uuid.UUID  `json:"createdBy"`
	Reason            string     `json:"reason,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
	PublishedAt       *time.Time `json:"publishedAt,omitempty"`
	Groups            []Group    `json:"groups"`
}

type SubjectKind string

const (
	SubjectUser          SubjectKind = "user"
	SubjectTeam          SubjectKind = "team"
	SubjectWorkspaceRole SubjectKind = "workspace_role"
	SubjectSystemRole    SubjectKind = "system_role"
)

type Permission string

const (
	PermissionView   Permission = "view"
	PermissionEdit   Permission = "edit"
	PermissionManage Permission = "manage"
)

type Effect string

const (
	EffectAllow Effect = "allow"
	EffectDeny  Effect = "deny"
)

type Grant struct {
	ID         uuid.UUID   `json:"id"`
	ProblemID  uuid.UUID   `json:"problemId"`
	Subject    SubjectKind `json:"subjectKind"`
	SubjectID  uuid.UUID   `json:"subjectId"`
	Permission Permission  `json:"permission"`
	Effect     Effect      `json:"effect"`
	ExpiresAt  *time.Time  `json:"expiresAt,omitempty"`
	CreatedBy  uuid.UUID   `json:"createdBy"`
	CreatedAt  time.Time   `json:"createdAt"`
}

type GrantInput struct {
	Subject    SubjectKind `json:"subjectKind"`
	SubjectID  uuid.UUID   `json:"subjectId"`
	Permission Permission  `json:"permission"`
	Effect     Effect      `json:"effect"`
	ExpiresAt  *time.Time  `json:"expiresAt,omitempty"`
	Reason     string      `json:"reason,omitempty"`
}

type storedProblem struct {
	Problem
	revisions         []Revision
	grants            []Grant
	draftHistory      []storedDraft
	meta              problemMeta
	publishedBaseline *publishedBaseline
}

type IdentityDirectory interface {
	IsAdmin(id uuid.UUID) bool
	TeamIDsForUser(id uuid.UUID) []uuid.UUID
}

// DomainPermissions is the domain evaluation surface used for the
// global/team/personal visibility tiers; *domain.Service satisfies it.  When
// unset (unit fixtures) problems fall back to the legacy visibility rules.
type DomainPermissions interface {
	Authorized(actor, domainID uuid.UUID, permission domain.Permission) bool
	AllowedByDefault(actor, domainID uuid.UUID, permission domain.Permission) bool
}

// TestAssetStore persists and validates immutable testcase file references.
type TestAssetStore func(actor uuid.UUID, slug string, asset Asset) (Asset, error)

func (s *Service) SetTestAssetStore(store TestAssetStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.testAssetStore = store
}

type Service struct {
	db                    *sql.DB
	testAssetStore        TestAssetStore
	statementPDFValidator func(uuid.UUID) error
	mu                    sync.RWMutex

	banks       map[uuid.UUID]Bank
	banksBySlug map[string]uuid.UUID
	types       map[string]TypeDefinition
	typeOrder   []string

	problems        map[uuid.UUID]*storedProblem
	problemsBySlug  map[string]uuid.UUID
	testdata        map[uuid.UUID]TestDataRevision
	problemTestData map[uuid.UUID][]uuid.UUID
	tagsByKey       map[string]Tag

	identities IdentityDirectory
	domains    DomainPermissions
}

func NewService(identities ...IdentityDirectory) *Service {
	mainBank := Bank{
		ID: uuid.New(), Slug: "main", DisplayName: "Main",
		Kind: BankKindLocal, Adapter: "builtin", IsPrimary: true, IsEnabled: true,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	types := map[string]TypeDefinition{
		"traditional":   {Code: "traditional", DisplayName: "Traditional", ExecutorKind: "batch", ConfigurationSchema: map[string]any{}, IsEnabled: true},
		"interactive":   {Code: "interactive", DisplayName: "Interactive", ExecutorKind: "interactive", ConfigurationSchema: map[string]any{"interactor": map[string]any{"type": "object"}}, IsEnabled: true},
		"communication": {Code: "communication", DisplayName: "Communication", ExecutorKind: "communication", ConfigurationSchema: map[string]any{"participants": map[string]any{"type": "integer", "minimum": 2}}, IsEnabled: true},
		"output_only":   {Code: "output_only", DisplayName: "Output only", ExecutorKind: "output_only", ConfigurationSchema: map[string]any{}, IsEnabled: true},
	}
	var identity IdentityDirectory
	if len(identities) != 0 {
		identity = identities[0]
	}
	return &Service{
		banks: map[uuid.UUID]Bank{mainBank.ID: mainBank}, banksBySlug: map[string]uuid.UUID{mainBank.Slug: mainBank.ID},
		types: types, typeOrder: []string{"traditional", "interactive", "communication", "output_only"},
		problems: map[uuid.UUID]*storedProblem{}, problemsBySlug: map[string]uuid.UUID{},
		testdata: map[uuid.UUID]TestDataRevision{}, problemTestData: map[uuid.UUID][]uuid.UUID{},
		tagsByKey:  map[string]Tag{},
		identities: identity,
	}
}

// SetDomainPermissions wires the domain evaluator; the api composition root
// calls it once after constructing the domain service.
func (s *Service) SetDomainPermissions(permissions DomainPermissions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.domains = permissions
}

func (s *Service) Banks() []Bank {
	if s.db != nil {
		var dbResult0 []Bank
		databaseError := s.runDatabase("", uuid.Nil, false, "Banks", "", func(rows *Service) error {
			dbResult0 = rows.Banks()
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Bank, 0, len(s.banks))
	for _, bank := range s.banks {
		out = append(out, bank)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsPrimary != out[j].IsPrimary {
			return out[i].IsPrimary
		}
		return out[i].Slug < out[j].Slug
	})
	return out
}

func (s *Service) CreateBank(actor uuid.UUID, input BankInput) (Bank, error) {
	if s.db != nil {
		var dbResult0 Bank
		var dbResult1 error
		databaseError := s.runDatabase("", actor, true, "CreateBank", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.CreateBank(actor, input)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if actor == uuid.Nil {
		return Bank{}, ErrUnauthorized
	}
	if s.identities == nil || !s.identities.IsAdmin(actor) {
		return Bank{}, ErrUnauthorized
	}
	input.Slug = strings.ToLower(strings.TrimSpace(input.Slug))
	if !validSlug(input.Slug) || strings.TrimSpace(input.DisplayName) == "" {
		return Bank{}, ErrInvalidInput
	}
	if input.Kind == "" {
		input.Kind = BankKindLocal
	}
	if input.Kind == BankKindRemote || strings.TrimSpace(input.Adapter) != "" && input.Adapter != "builtin" {
		return Bank{}, ErrRemoteBank
	}
	if input.Kind != BankKindLocal || input.Adapter != "builtin" {
		return Bank{}, ErrInvalidInput
	}
	if _, exists := s.banksBySlug[input.Slug]; exists {
		return Bank{}, ErrSlugExists
	}
	enabled := true
	if input.IsEnabled != nil {
		enabled = *input.IsEnabled
	}
	now := time.Now().UTC()
	bank := Bank{
		ID: uuid.New(), Slug: input.Slug, DisplayName: strings.TrimSpace(input.DisplayName),
		Kind: BankKindLocal, Adapter: "builtin", IsEnabled: enabled, Config: cloneMap(input.Config),
		CreatedAt: now, UpdatedAt: now,
	}
	s.banks[bank.ID] = bank
	s.banksBySlug[bank.Slug] = bank.ID

	return bank, nil
}

func (s *Service) Types() []TypeDefinition {
	if s.db != nil {
		var dbResult0 []TypeDefinition
		databaseError := s.runDatabase("", uuid.Nil, false, "Types", "", func(rows *Service) error {
			dbResult0 = rows.Types()
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]TypeDefinition, 0, len(s.typeOrder))
	for _, code := range s.typeOrder {
		out = append(out, s.types[code])
	}
	return out
}

func (s *Service) IntegrityIssues() []IntegrityIssue {
	if s.db != nil {
		var dbResult0 []IntegrityIssue
		databaseError := s.runDatabase("", uuid.Nil, false, "IntegrityIssues", "", func(rows *Service) error {
			dbResult0 = rows.IntegrityIssues()
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	issues := make([]IntegrityIssue, 0)
	for _, p := range s.problems {
		reason := ""
		switch {
		case p.CurrentRevisionID == uuid.Nil:
			reason = "current_revision_id_is_zero"
		default:
			if _, ok := p.currentRevision(); !ok {
				reason = "current_revision_does_not_exist"
			}
		}
		if reason != "" {
			issues = append(issues, IntegrityIssue{
				ProblemID: p.ID, Slug: p.Slug, CurrentRevisionID: p.CurrentRevisionID, Reason: reason,
			})
		}
	}
	sort.Slice(issues, func(i, j int) bool { return issues[i].Slug < issues[j].Slug })
	return issues
}

// ListFilter scopes problem listings.  DomainFilter follows the domain
// mirroring semantics: the zero UUID (root) lists root-domain problems plus
// other domains' globally exposed mirrors; a team or personal UUID lists
// only that domain's home-owned problems (exposure never moves ownership).
type ListFilter struct {
	DomainID *uuid.UUID
	OwnerID  uuid.UUID
	BankID   uuid.UUID
	// BankIDs is the multi-bank form of BankID (a problem matches when it
	// belongs to ANY of the listed banks); both compose with an OR.
	BankIDs []uuid.UUID
	// Advanced-search filters (all optional, AND-composed): q matches the
	// slug, any locale title, and tag names case-insensitively; difficulty
	// and tags narrow the curation metadata exactly (tags: every requested
	// tag must be present); visibility narrows the current revision's
	// visibility exactly (public/unlisted/private/archived).
	Q          string
	Difficulty Difficulty
	Tags       []string
	Visibility string
}

func (s *Service) ListProblems(actor uuid.UUID, filter ...ListFilter) []ProblemSummary {
	if s.db != nil {
		var dbResult0 []ProblemSummary
		databaseError := s.runDatabase("", actor, false, "ListProblems", "", func(rows *Service) error {
			dbResult0 = rows.ListProblems(actor, filter...)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	var f ListFilter
	if len(filter) != 0 {
		f = filter[0]
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ProblemSummary, 0, len(s.problems))
	for _, p := range s.problems {
		if p.DeletedAt != nil {
			continue
		}
		p = s.readerRevisionLocked(actor, p)
		if p == nil {
			continue
		}
		if f.DomainID != nil && !problemInDomainScope(p, *f.DomainID) {
			continue
		}
		if f.OwnerID != uuid.Nil && p.OwnerID != f.OwnerID {
			continue
		}
		if f.BankID != uuid.Nil && len(f.BankIDs) == 0 && p.BankID != f.BankID {
			continue
		}
		if len(f.BankIDs) > 0 {
			hit := false
			for _, bank := range f.BankIDs {
				if p.BankID == bank {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		if f.Visibility != "" && string(p.Current().Visibility) != f.Visibility {
			continue
		}
		if !problemMatchesSearch(p, f) {
			continue
		}
		// Same visibility predicate as the detail endpoint (canReadLocked:
		// public-in-domain obeys the domain wall, exposure bypasses it);
		// unlisted stays link-only and never appears in listings.
		visible := s.canReadLocked(actor, p)
		if p.Current().Visibility == VisibilityUnlisted {
			visible = s.canLocked(actor, p, PermissionView)
		}
		if visible {
			summary := s.summaryLocked(p)
			if !s.canLocked(actor, p, PermissionEdit) {
				summary.CurrentRevision.TypeConfig = projectedTypeConfig(summary.CurrentRevision.TypeConfig)
			}
			out = append(out, summary)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

func (s *Service) CreateProblem(actor uuid.UUID, input ProblemInput) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase("", actor, true, "CreateProblem", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.CreateProblem(actor, input)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if actor == uuid.Nil {
		return ProblemDetail{}, ErrUnauthorized
	}
	input.Slug = strings.ToLower(strings.TrimSpace(input.Slug))
	if !validSlug(input.Slug) {
		return ProblemDetail{}, ErrInvalidInput
	}
	if _, exists := s.problemsBySlug[input.Slug]; exists {
		return ProblemDetail{}, ErrSlugExists
	}
	if input.DomainID == uuid.Nil {
		// Personal problems default to the global root domain; the domain
		// evaluator then distinguishes the personal tier (default-allow,
		// private visibility) from team domains (problem.create bit,
		// domain-visible default).
		input.DomainID = domain.GlobalDomainID
	}
	if s.domains != nil {
		if input.DomainID == domain.GlobalDomainID {
			if !s.domains.AllowedByDefault(actor, input.DomainID, domain.PermProblemCreate) {
				return ProblemDetail{}, ErrUnauthorized
			}
		} else if !s.domains.Authorized(actor, input.DomainID, domain.PermProblemCreate) {
			return ProblemDetail{}, ErrUnauthorized
		}
	}
	if input.Visibility == "" {
		// Spec defaults: team-created problems are team-visible; personal
		// problems in the global domain stay owner-only until published.
		if input.DomainID != domain.GlobalDomainID {
			input.Visibility = VisibilityPublic
		} else {
			input.Visibility = VisibilityPrivate
		}
	}
	bankID := s.primaryBankIDLocked()
	if input.BankID != nil && *input.BankID != uuid.Nil {
		bankID = *input.BankID
	}
	bank, ok := s.banks[bankID]
	if !ok || !bank.IsEnabled || bank.Kind != BankKindLocal {
		return ProblemDetail{}, ErrInvalidInput
	}
	// Judge-config assets normalize before validation: inline code uploads
	// as problem-bound testdata files, uploaded ids are category-checked.
	materialized, err := s.materializeTypeConfigLocked(actor, input.Slug, input.TypeConfig)
	if err != nil {
		return ProblemDetail{}, err
	}
	input.TypeConfig = materialized
	if !s.validTypeLocked(input.TypeCode, input.TypeConfig) {
		return ProblemDetail{}, ErrInvalidInput
	}
	if !validVisibility(input.Visibility) || !validLimits(input.TimeLimitMS, input.MemoryLimitKB) {
		return ProblemDetail{}, ErrInvalidInput
	}
	if !validRevisionReason(input.Reason) {
		return ProblemDetail{}, ErrInvalidInput
	}
	var names []string
	for _, raw := range input.Tags {
		name, err := normalizeTagName(raw)
		if err != nil {
			return ProblemDetail{}, ErrInvalidInput
		}
		names = append(names, name)
	}
	if len(names) > MaxTagsPerProblem {
		return ProblemDetail{}, ErrInvalidInput
	}
	if input.Difficulty != nil && !validDifficulty(*input.Difficulty) {
		return ProblemDetail{}, ErrInvalidInput
	}
	if input.Languages == nil {
		input.Languages = DefaultProblemLanguages()
	}
	if err := ValidateProblemLanguages(input.Languages); err != nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	locales, err := s.normalizeBranches(input.Branches)
	if err != nil {
		return ProblemDetail{}, err
	}
	now := time.Now().UTC()
	p := &storedProblem{Problem: Problem{
		ID: uuid.New(), BankID: bank.ID, DomainID: input.DomainID, Slug: input.Slug, OwnerID: actor,
		CreatedAt: now, UpdatedAt: now,
	}}
	if len(names) > 0 {
		for i, name := range names {
			names[i] = s.ensureTagLocked(name)
		}
		p.meta.TagNames = names
	}
	if input.Difficulty != nil {
		p.meta.Difficulty = *input.Difficulty
	}
	if len(input.Languages) > 0 {
		p.Languages = append([]ProblemLanguage(nil), input.Languages...)
	}
	revision := Revision{
		ID: uuid.New(), ProblemID: p.ID, RevisionNo: 1, Visibility: input.Visibility,
		TypeCode: input.TypeCode, TypeConfig: cloneMap(input.TypeConfig),
		TimeLimitMS: input.TimeLimitMS, MemoryLimitKB: input.MemoryLimitKB,
		Branches:  locales,
		CreatedBy: actor, Reason: normalizeRevisionReason(input.Reason), CreatedAt: now, State: StateDraft,
		metadata: metadataOf(p),
	}
	p.revisions = append(p.revisions, revision)
	p.CurrentRevisionID = revision.ID
	s.problems[p.ID] = p
	s.problemsBySlug[p.Slug] = p.ID

	return s.actorDetailLocked(actor, p), nil
}

func (s *Service) Problem(actor uuid.UUID, slug string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "Problem", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.Problem(actor, slug)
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
	if p == nil || p.DeletedAt != nil || !s.canReadLocked(actor, p) {
		return ProblemDetail{}, ErrNotFound
	}
	detail := s.actorDetailLocked(actor, p)
	if !s.canLocked(actor, p, PermissionEdit) {
		detail, _ = PublishedDetail(detail)
		detail.Revisions = publishedRevisions(detail.Revisions)
	}
	return detail, nil
}

// ReaderProblem is the HTTP-facing read: same visibility rule as Problem,
// but actors without edit rights receive the SubmissionConfig projection
// instead of the full typeConfig (secret checker/interactor/harness/header/
// wrap assets never leave the service for readers).  Internal pipelines
// (judge, grants) keep using Problem for the full configuration.
func (s *Service) ReaderProblem(actor uuid.UUID, slug string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "ReaderProblem", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.ReaderProblem(actor, slug)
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
	if p == nil || p.DeletedAt != nil || !s.canReadLocked(actor, p) {
		return ProblemDetail{}, ErrNotFound
	}
	return s.readerDetailLocked(actor, p), nil
}

// SystemReaderProblem is the contest read path: the caller has already made
// its own contest authorization decision (registration + window + contest
// visibility); the service still applies the reader projection unless the
// actor holds edit rights on the problem itself.
func (s *Service) SystemReaderProblem(actor uuid.UUID, slug string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "SystemReaderProblem", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.SystemReaderProblem(actor, slug)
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
	if p == nil || p.DeletedAt != nil || s.readerRevisionLocked(actor, p) == nil {
		return ProblemDetail{}, ErrNotFound
	}
	return s.readerDetailLocked(actor, p), nil
}

// readerDetailLocked projects every revision's typeConfig for non-editors.
func (s *Service) readerDetailLocked(actor uuid.UUID, p *storedProblem) ProblemDetail {
	detail := s.actorDetailLocked(actor, p)
	if s.canLocked(actor, p, PermissionEdit) {
		return detail
	}
	if published, ok := PublishedDetail(detail); ok {
		detail = published
	}
	detail.Revisions = publishedRevisions(detail.Revisions)
	detail.CurrentRevision.TypeConfig = projectedTypeConfig(detail.CurrentRevision.TypeConfig)
	for i := range detail.Revisions {
		detail.Revisions[i].TypeConfig = projectedTypeConfig(detail.Revisions[i].TypeConfig)
	}
	return detail
}

// ReaderRevisions is the projection counterpart of Revisions.
func (s *Service) ReaderRevisions(actor uuid.UUID, slug string) ([]Revision, error) {
	if s.db != nil {
		var dbResult0 []Revision
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "ReaderRevisions", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.ReaderRevisions(actor, slug)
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
	if p == nil || !s.canReadLocked(actor, p) {
		return nil, ErrNotFound
	}
	revisions := cloneRevisionsDescending(p.revisions)
	if !s.canLocked(actor, p, PermissionEdit) {
		published := make([]Revision, 0, len(revisions))
		for i := range revisions {
			if revisions[i].State != StateActive || revisions[i].PublishedAt == nil {
				continue
			}
			revisions[i].TypeConfig = projectedTypeConfig(revisions[i].TypeConfig)
			published = append(published, revisions[i])
		}
		revisions = published
	}
	return revisions, nil
}

// SystemProblem returns the problem without actor visibility filtering.  It
// is reserved for backend evaluators (the contest temporary-privilege
// bypass) that have already made their own authorization decision; it never
// serves user-facing requests directly.
func (s *Service) SystemProblem(slug string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, uuid.Nil, false, "SystemProblem", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.SystemProblem(slug)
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
	if p == nil || p.DeletedAt != nil {
		return ProblemDetail{}, ErrNotFound
	}
	return s.detailLocked(p), nil
}

func (s *Service) UpdateProblem(actor uuid.UUID, slug string, update ProblemUpdate) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "UpdateProblem", update.Reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.UpdateProblem(actor, slug, update)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return ProblemDetail{}, pNotFound(p)
	}
	return s.updateProblemLocked(actor, p, update)
}

func (s *Service) updateProblemLocked(actor uuid.UUID, p *storedProblem, update ProblemUpdate) (ProblemDetail, error) {
	current, ok := p.currentRevision()
	if !ok {
		return ProblemDetail{}, ErrInvalidCurrentRevision
	}
	p.preservePublishedMetadata()
	now := time.Now().UTC()
	next := Revision{
		ID: uuid.New(), ProblemID: p.ID, RevisionNo: len(p.revisions) + 1, Visibility: current.Visibility,
		TypeCode: current.TypeCode, TypeConfig: cloneMap(current.TypeConfig),
		TimeLimitMS: current.TimeLimitMS, MemoryLimitKB: current.MemoryLimitKB,
		Branches: cloneBranches(current.Branches), CreatedBy: actor,
		Reason: normalizeRevisionReason(update.Reason), CreatedAt: now, State: StateDraft,
		metadata: metadataOf(p),
	}
	if update.Visibility != nil {
		next.Visibility = *update.Visibility
	}
	if update.TypeCode != nil {
		next.TypeCode = *update.TypeCode
	}
	if update.TypeConfig != nil {
		materialized, err := s.materializeTypeConfigLocked(actor, p.Slug, *update.TypeConfig)
		if err != nil {
			return ProblemDetail{}, err
		}
		next.TypeConfig = materialized
	}
	if update.TimeLimitMS != nil {
		next.TimeLimitMS = *update.TimeLimitMS
	}
	if update.MemoryLimitKB != nil {
		next.MemoryLimitKB = *update.MemoryLimitKB
	}
	if update.Branches != nil {
		next.Branches = cloneBranches(*update.Branches)
	}
	if !validVisibility(next.Visibility) || !s.validTypeLocked(next.TypeCode, next.TypeConfig) ||
		!validLimits(next.TimeLimitMS, next.MemoryLimitKB) ||
		!validRevisionReason(update.Reason) {
		return ProblemDetail{}, ErrInvalidInput
	}
	locales, err := s.normalizeBranches(next.Branches)
	if err != nil {
		return ProblemDetail{}, err
	}
	next.Branches = locales
	return s.commitRevisionLocked(actor, p, next)
}

func (s *Service) DeleteProblem(actor uuid.UUID, slug, reason string) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(slug, actor, true, "DeleteProblem", reason, func(rows *Service) error {
			dbResult0 = rows.DeleteProblem(actor, slug, reason)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	if !validRevisionReason(reason) {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canLocked(actor, p, PermissionManage) {
		return ErrNotFound
	}
	now := time.Now().UTC()
	current, ok := p.currentRevision()
	if !ok {
		return ErrInvalidCurrentRevision
	}
	current.ID = uuid.New()
	current.RevisionNo = len(p.revisions) + 1
	current.CreatedBy = actor
	current.Reason = normalizeRevisionReason(reason)
	current.CreatedAt = now
	current.PublishedAt = nil
	current.State = StateRetracted
	current.Branches = cloneBranches(current.Branches)
	current.TypeConfig = cloneMap(current.TypeConfig)
	if _, err := s.commitRevisionLocked(actor, p, current); err != nil {
		return err
	}
	p.DeletedAt = &now
	p.UpdatedAt = now
	return nil
}

func (s *Service) RestoreProblem(actor uuid.UUID, slug, reason string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "RestoreProblem", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.RestoreProblem(actor, slug, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if !validRevisionReason(reason) {
		return ProblemDetail{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canLocked(actor, p, PermissionManage) {
		return ProblemDetail{}, ErrNotFound
	}
	if p.DeletedAt == nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	var source Revision
	for _, revision := range p.revisions {
		if revision.State != StateRetracted {
			source = revision
		}
	}
	if source.ID == uuid.Nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	source.metadata = cloneMetadata(p.metadataFor(source))
	now := time.Now().UTC()
	source.ID = uuid.New()
	source.RevisionNo = len(p.revisions) + 1
	source.CreatedBy = actor
	source.Reason = normalizeRevisionReason(reason)
	source.CreatedAt = now
	source.State = StateActive
	source.PublishedAt = &now
	source.Branches = cloneBranches(source.Branches)
	source.TypeConfig = cloneMap(source.TypeConfig)
	if _, err := s.commitRevisionLocked(actor, p, source); err != nil {
		return ProblemDetail{}, err
	}
	p.DeletedAt = nil
	p.UpdatedAt = now
	return s.actorDetailLocked(actor, p), nil
}

func (s *Service) Revisions(actor uuid.UUID, slug string) ([]Revision, error) {
	if s.db != nil {
		var dbResult0 []Revision
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "Revisions", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.Revisions(actor, slug)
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
	if p == nil || !s.canReadLocked(actor, p) {
		return nil, ErrNotFound
	}
	return cloneRevisionsDescending(p.revisions), nil
}

func (s *Service) RestoreRevision(actor uuid.UUID, slug string, revisionID uuid.UUID, reason string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "RestoreRevision", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.RestoreRevision(actor, slug, revisionID, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if !validRevisionReason(reason) {
		return ProblemDetail{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canLocked(actor, p, PermissionEdit) {
		return ProblemDetail{}, ErrNotFound
	}
	for _, old := range p.revisions {
		if old.ID == revisionID {
			next := old
			next.metadata = cloneMetadata(p.metadataFor(old))
			next.ID = uuid.New()
			next.RevisionNo = len(p.revisions) + 1
			next.CreatedBy = actor
			next.Reason = normalizeRevisionReason(reason)
			next.CreatedAt = time.Now().UTC()
			next.PublishedAt = nil
			next.State = StateDraft
			next.Branches = cloneBranches(old.Branches)
			next.TypeConfig = cloneMap(old.TypeConfig)
			return s.commitRevisionLocked(actor, p, next)
		}
	}
	return ProblemDetail{}, ErrNotFound
}

func (s *Service) PublishRevision(actor uuid.UUID, slug string, revisionID uuid.UUID, reason string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "PublishRevision", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.PublishRevision(actor, slug, revisionID, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if revisionID == uuid.Nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	if !validRevisionReason(reason) {
		return ProblemDetail{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canLocked(actor, p, PermissionEdit) {
		return ProblemDetail{}, ErrNotFound
	}
	for _, old := range p.revisions {
		if old.ID != revisionID {
			continue
		}
		now := time.Now().UTC()
		next := old
		next.metadata = cloneMetadata(p.metadataFor(old))
		next.ID = uuid.New()
		next.RevisionNo = len(p.revisions) + 1
		next.CreatedBy = actor
		next.Reason = normalizeRevisionReason(reason)
		next.CreatedAt = now
		next.PublishedAt = &now
		next.State = StateActive
		next.Branches = cloneBranches(old.Branches)
		next.TypeConfig = cloneMap(old.TypeConfig)
		return s.commitRevisionLocked(actor, p, next)
	}
	return ProblemDetail{}, ErrNotFound
}

func (s *Service) Branches(actor uuid.UUID, slug string) ([]LocalizedContent, error) {
	if s.db != nil {
		var dbResult0 []LocalizedContent
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "Branches", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.Branches(actor, slug)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	detail, err := s.Problem(actor, slug)
	if err != nil {
		return nil, err
	}
	return detail.CurrentRevision.Branches, nil
}

func (s *Service) PutBranch(actor uuid.UUID, slug string, branch string, content LocalizedContent, reason string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "PutBranch", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.PutBranch(actor, slug, branch, content, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	branch = strings.TrimSpace(branch)
	if !validRevisionReason(reason) || !validBranch(branch) || !validBranch(content.Branch) || branch != content.Branch {
		return ProblemDetail{}, ErrInvalidInput
	}
	content.Branch = branch
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return ProblemDetail{}, ErrNotFound
	}
	current, ok := p.currentRevision()
	if !ok {
		return ProblemDetail{}, ErrInvalidCurrentRevision
	}
	locales := cloneBranches(current.Branches)
	found := false
	for i := range locales {
		if locales[i].Branch == content.Branch {
			locales[i] = content
			found = true
		}
	}
	if !found {
		locales = append(locales, content)
	}
	return s.updateProblemLocked(actor, p, ProblemUpdate{Branches: &locales, Reason: reason})
}

func (s *Service) DeleteBranch(actor uuid.UUID, slug string, branch, reason string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "DeleteBranch", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.DeleteBranch(actor, slug, branch, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if !validRevisionReason(reason) || !validBranch(branch) {
		return ProblemDetail{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return ProblemDetail{}, ErrNotFound
	}
	current, ok := p.currentRevision()
	if !ok {
		return ProblemDetail{}, ErrInvalidCurrentRevision
	}
	locales := cloneBranches(current.Branches)
	filtered := locales[:0]
	for _, item := range locales {
		if item.Branch != branch {
			filtered = append(filtered, item)
		}
	}
	if len(filtered) == 0 || len(filtered) == len(locales) {
		return ProblemDetail{}, ErrInvalidInput
	}
	return s.updateProblemLocked(actor, p, ProblemUpdate{Branches: &filtered, Reason: reason})
}

func (s *Service) TestDataRevision(actor uuid.UUID, slug, id string) (TestDataRevision, error) {
	if s.db != nil {
		var dbResult0 TestDataRevision
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "TestDataRevision", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.TestDataRevision(actor, slug, id)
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
	revisionID, err := uuid.Parse(strings.TrimSpace(id))
	if err != nil || p == nil || !s.canReadLocked(actor, p) {
		return TestDataRevision{}, ErrNotFound
	}
	revision, ok := s.testdata[revisionID]
	if !ok || revision.ProblemID != p.ID {
		return TestDataRevision{}, ErrNotFound
	}
	return revision, nil
}
func (s *Service) LatestPublishedTestData(actor uuid.UUID, slug string) (TestDataRevision, error) {
	if s.db != nil {
		var dbResult0 TestDataRevision
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "LatestPublishedTestData", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.LatestPublishedTestData(actor, slug)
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
	if p == nil || p.DeletedAt != nil || !s.canReadLocked(actor, p) {
		return TestDataRevision{}, ErrNotFound
	}
	revision, ok := s.latestPublishedTestdataLocked(p.ID)
	if !ok {
		return TestDataRevision{}, ErrNotFound
	}
	return revision, nil
}

// SystemLatestPublishedTestData is the SystemProblem counterpart for the
// judge pipeline: no actor visibility filter, same published-revision rule.
func (s *Service) SystemLatestPublishedTestData(slug string) (TestDataRevision, error) {
	if s.db != nil {
		var dbResult0 TestDataRevision
		var dbResult1 error
		databaseError := s.runDatabase(slug, uuid.Nil, false, "SystemLatestPublishedTestData", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.SystemLatestPublishedTestData(slug)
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
	if p == nil || p.DeletedAt != nil {
		return TestDataRevision{}, ErrNotFound
	}
	if revision, ok := s.latestPublishedTestdataLocked(p.ID); ok {
		return revision, nil
	}
	return TestDataRevision{}, ErrNotFound
}

func (s *Service) Can(actor uuid.UUID, slug string, permission Permission) bool {
	if s.db != nil {
		var dbResult0 bool
		databaseError := s.runDatabase(slug, actor, false, "Can", "", func(rows *Service) error {
			dbResult0 = rows.Can(actor, slug, permission)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	return p != nil && s.canLocked(actor, p, permission)
}

func (s *Service) CanManage(actor uuid.UUID, slug string) bool {
	if s.db != nil {
		var dbResult0 bool
		databaseError := s.runDatabase(slug, actor, false, "CanManage", "", func(rows *Service) error {
			dbResult0 = rows.CanManage(actor, slug)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	return s.Can(actor, slug, PermissionManage)
}

func (s *Service) Grants(actor uuid.UUID, slug string) ([]Grant, error) {
	if s.db != nil {
		var dbResult0 []Grant
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, false, "Grants", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.Grants(actor, slug)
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
	if p == nil || !s.canLocked(actor, p, PermissionManage) {
		return nil, ErrNotFound
	}
	return append([]Grant(nil), p.grants...), nil
}

func (s *Service) CreateGrant(actor uuid.UUID, slug string, input GrantInput) ([]Grant, error) {
	if s.db != nil {
		var dbResult0 []Grant
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "CreateGrant", input.Reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.CreateGrant(actor, slug, input)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canLocked(actor, p, PermissionManage) {
		return nil, ErrNotFound
	}
	if !validSubject(input.Subject) || input.SubjectID == uuid.Nil ||
		!validPermission(input.Permission) || !validEffect(input.Effect) || strings.TrimSpace(input.Reason) == "" {
		return nil, ErrInvalidInput
	}
	if input.ExpiresAt != nil && !input.ExpiresAt.After(time.Now().UTC()) {
		return nil, ErrInvalidInput
	}
	for _, grant := range p.grants {
		if grant.Subject == input.Subject && grant.SubjectID == input.SubjectID && grant.Permission == input.Permission {
			return nil, ErrInvalidInput
		}
	}
	grant := Grant{
		ID: uuid.New(), ProblemID: p.ID, Subject: input.Subject, SubjectID: input.SubjectID,
		Permission: input.Permission, Effect: input.Effect, ExpiresAt: input.ExpiresAt,
		CreatedBy: actor, CreatedAt: time.Now().UTC(),
	}
	p.grants = append(p.grants, grant)
	return append([]Grant(nil), p.grants...), nil
}

func (s *Service) UpdateGrant(actor uuid.UUID, slug, grantID string, input GrantInput) ([]Grant, error) {
	if s.db != nil {
		var dbResult0 []Grant
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "UpdateGrant", input.Reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.UpdateGrant(actor, slug, grantID, input)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canLocked(actor, p, PermissionManage) {
		return nil, ErrNotFound
	}
	id, err := uuid.Parse(strings.TrimSpace(grantID))
	if err != nil || !validSubject(input.Subject) || input.SubjectID == uuid.Nil ||
		!validPermission(input.Permission) || !validEffect(input.Effect) || strings.TrimSpace(input.Reason) == "" {
		return nil, ErrInvalidInput
	}
	for i := range p.grants {
		if p.grants[i].ID == id {
			p.grants[i].Subject = input.Subject
			p.grants[i].SubjectID = input.SubjectID
			p.grants[i].Permission = input.Permission
			p.grants[i].Effect = input.Effect
			p.grants[i].ExpiresAt = input.ExpiresAt
			return append([]Grant(nil), p.grants...), nil
		}
	}
	return nil, ErrNotFound
}

func (s *Service) DeleteGrant(actor uuid.UUID, slug, grantID string) ([]Grant, error) {
	if s.db != nil {
		var dbResult0 []Grant
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "DeleteGrant", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.DeleteGrant(actor, slug, grantID)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canLocked(actor, p, PermissionManage) {
		return nil, ErrNotFound
	}
	id, err := uuid.Parse(strings.TrimSpace(grantID))
	if err != nil {
		return nil, ErrInvalidInput
	}
	for i := range p.grants {
		if p.grants[i].ID == id {
			p.grants = append(p.grants[:i], p.grants[i+1:]...)
			return append([]Grant(nil), p.grants...), nil
		}
	}
	return nil, ErrNotFound
}

func (s *Service) problemBySlugLocked(slug string) *storedProblem {
	id, ok := s.problemsBySlug[strings.ToLower(strings.TrimSpace(slug))]
	if !ok {
		return nil
	}
	return s.problems[id]
}

func (p *storedProblem) Current() Revision {
	for i := range p.revisions {
		if p.revisions[i].ID == p.CurrentRevisionID {
			return p.revisions[i]
		}
	}
	return Revision{}
}

func (p *storedProblem) currentRevision() (Revision, bool) {
	for i := range p.revisions {
		if p.revisions[i].ID == p.CurrentRevisionID {
			return p.revisions[i], true
		}
	}
	return Revision{}, false
}

func (p *storedProblem) revisionByID(id uuid.UUID) (Revision, bool) {
	for _, revision := range p.revisions {
		if revision.ID == id {
			return revision, true
		}
	}
	return Revision{}, false
}

func (s *Service) summaryLocked(p *storedProblem) ProblemSummary {
	return s.summaryOptionsLocked(p, false)
}

// summaryOptionsLocked builds the summary; includeTemplates controls
// whether per-language starter templates ride along (detail view yes —
// the editor pre-fills from them — list summaries stay lean).
func (s *Service) summaryOptionsLocked(p *storedProblem, includeTemplates bool) ProblemSummary {
	summary := ProblemSummary{Problem: p.Problem, Bank: s.banks[p.BankID], CurrentRevision: cloneRevision(p.Current())}
	summary.Tags, summary.Difficulty = s.viewMetaLocked(p)
	summary.MetaUpdatedBy, summary.MetaUpdatedAt = p.meta.UpdatedBy, p.meta.UpdatedAt
	if len(summary.Languages) > 0 {
		summary.Languages = append([]ProblemLanguage(nil), summary.Languages...)
	}
	if !includeTemplates {
		for i := range summary.Languages {
			summary.Languages[i].Template = ""
		}
	}
	return summary
}

func (s *Service) detailLocked(p *storedProblem) ProblemDetail {
	detail := ProblemDetail{
		ProblemSummary: s.summaryOptionsLocked(p, true),
		Revisions:      cloneRevisionsDescending(p.revisions),
		Grants:         append(make([]Grant, 0, len(p.grants)), p.grants...),
	}
	detail.CurrentRevision.metadata = cloneMetadata(p.metadataFor(detail.CurrentRevision))
	for i := range detail.Revisions {
		detail.Revisions[i].metadata = cloneMetadata(p.metadataFor(detail.Revisions[i]))
	}
	return detail
}

func (s *Service) actorDetailLocked(actor uuid.UUID, p *storedProblem) ProblemDetail {
	detail := s.detailLocked(p)
	detail.Permissions = &ProblemPermissions{Edit: s.canLocked(actor, p, PermissionEdit), AssignPermissions: s.canLocked(actor, p, PermissionManage)}
	return detail
}

func (s *Service) commitRevisionLocked(actor uuid.UUID, p *storedProblem, revision Revision) (ProblemDetail, error) {
	// This operation is the in-memory transaction boundary: both fields are
	// mutated together while the service write lock is held. A real ID is
	// allocated before the current pointer can reference it.
	if revision.ID == uuid.Nil || revision.ProblemID != p.ID || revision.RevisionNo != len(p.revisions)+1 {
		return ProblemDetail{}, ErrInvalidCurrentRevision
	}
	if revision.metadata == nil {
		revision.metadata = metadataOf(p)
	}
	p.revisions = append(p.revisions, revision)
	p.CurrentRevisionID = revision.ID
	p.UpdatedAt = revision.CreatedAt
	if metadata := revision.metadata; metadata != nil {
		p.meta = cloneMetadata(metadata).Meta
		p.Languages = append([]ProblemLanguage(nil), metadata.Languages...)
	}

	return s.actorDetailLocked(actor, p), nil
}

// problemMatchesSearch applies the advanced-search filters: q is a
// case-insensitive substring over slug, any locale title and tag names;
// difficulty must match exactly; every requested tag must be present.
func problemMatchesSearch(p *storedProblem, f ListFilter) bool {
	if f.Difficulty != 0 && p.meta.Difficulty != f.Difficulty {
		return false
	}
	if len(f.Tags) > 0 {
		have := map[string]bool{}
		for _, name := range p.meta.TagNames {
			have[strings.ToLower(name)] = true
		}
		for _, want := range f.Tags {
			if !have[strings.ToLower(strings.TrimSpace(want))] {
				return false
			}
		}
	}
	q := strings.ToLower(strings.TrimSpace(f.Q))
	if q == "" {
		return true
	}
	if strings.Contains(strings.ToLower(p.Slug), q) {
		return true
	}
	for _, name := range p.meta.TagNames {
		if strings.Contains(strings.ToLower(name), q) {
			return true
		}
	}
	for _, locale := range p.revisions {
		if locale.ID != p.CurrentRevisionID {
			continue
		}
		for _, content := range locale.Branches {
			if strings.Contains(strings.ToLower(content.Title), q) {
				return true
			}
		}
	}
	return false
}

// ApplyTranslatedBranch commits an AI-translated branch authored by actor.
// Translation is deliberately open to any logged-in user (not only the
// problem's editors): the new revision records them as the author and the
// reason marks the write as a machine-assisted translation.  The caller
// names the branch (e.g. AI-中译英-20260930); an existing branch with the
// same name is replaced (same-day re-translate overwrites in place).
func (s *Service) ApplyTranslatedBranch(actor uuid.UUID, slug string, content LocalizedContent, reason string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "ApplyTranslatedBranch", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.ApplyTranslatedBranch(actor, slug, content, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	content.Branch = strings.TrimSpace(content.Branch)
	content.Language = canonicalLocale(content.Language)
	if actor == uuid.Nil || !validBranch(content.Branch) || !validLanguage(content.Language) ||
		strings.TrimSpace(content.Title) == "" {
		return ProblemDetail{}, ErrInvalidInput
	}
	if !validRevisionReason(reason) {
		return ProblemDetail{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(strings.ToLower(strings.TrimSpace(slug)))
	if p == nil || p.DeletedAt != nil {
		return ProblemDetail{}, ErrNotFound
	}
	current, ok := p.currentRevision()
	if !ok {
		return ProblemDetail{}, ErrInvalidCurrentRevision
	}
	if err := s.validateStatement(content); err != nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	locales := cloneBranches(current.Branches)
	replaced := false
	for i := range locales {
		if locales[i].Branch == content.Branch {
			locales[i] = content
			replaced = true
		}
	}
	if !replaced {
		locales = append(locales, content)
	}
	return s.updateProblemLocked(actor, p, ProblemUpdate{Branches: &locales, Reason: reason})
}

// problemInDomainScope: root scope (zero UUID) covers home-owned root
// problems (legacy zero DomainID included) and other domains' globally
// exposed mirrors; any other scope is exact home-domain ownership.
func problemInDomainScope(p *storedProblem, domainID uuid.UUID) bool {
	if domainID == uuid.Nil {
		return p.DomainID == uuid.Nil || p.IsGloballyExposed
	}
	return p.DomainID == domainID
}

func (s *Service) canReadLocked(actor uuid.UUID, p *storedProblem) bool {
	p = s.readerRevisionLocked(actor, p)
	if p == nil {
		return false
	}
	if p.Current().Visibility == VisibilityPublic || p.Current().Visibility == VisibilityUnlisted {
		// Global promotion overrides domain ownership; otherwise public means
		// "public inside the owning domain": team problems stay readable by
		// domain members holding problem.view, root-domain problems by
		// everyone.  Without an evaluator (unit fixtures) the legacy rule
		// keeps public readable by all.
		if p.IsGloballyExposed || s.domains == nil || p.DomainID == domain.GlobalDomainID {
			return true
		}
		return s.domains.Authorized(actor, p.DomainID, domain.PermProblemView)
	}
	return s.canLocked(actor, p, PermissionView)
}

// SetGlobalExposure promotes (or demotes) a domain problem to site-wide
// visibility.  Platform administrators only — this is the "管理员可提升为
// 全域公开" tier transition, recorded with a mandatory reason.
func (s *Service) SetGlobalExposure(actor uuid.UUID, slug string, exposed bool, reason string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "SetGlobalExposure", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.SetGlobalExposure(actor, slug, exposed, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return ProblemDetail{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identities == nil || !s.identities.IsAdmin(actor) {
		return ProblemDetail{}, ErrUnauthorized
	}
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil {
		return ProblemDetail{}, ErrNotFound
	}
	p.IsGloballyExposed = exposed
	p.UpdatedAt = time.Now().UTC()

	return s.actorDetailLocked(actor, p), nil
}

func (s *Service) canLocked(actor uuid.UUID, p *storedProblem, permission Permission) bool {
	if actor == uuid.Nil {
		return false
	}
	if actor == p.OwnerID || s.identities != nil && s.identities.IsAdmin(actor) {
		return true
	}
	// Permission administration is reserved to the author and site admins.
	// Even a historical manage grant must never delegate this authority.
	if permission == PermissionManage {
		return false
	}
	teams := make(map[uuid.UUID]struct{})
	if s.identities != nil {
		for _, teamID := range s.identities.TeamIDsForUser(actor) {
			teams[teamID] = struct{}{}
		}
	}
	var allowed, denied bool
	for _, grant := range p.grants {
		if grant.ExpiresAt != nil && !grant.ExpiresAt.After(time.Now().UTC()) {
			continue
		}
		subjectMatches := grant.Subject == SubjectUser && grant.SubjectID == actor
		if !subjectMatches && grant.Subject == SubjectTeam {
			_, subjectMatches = teams[grant.SubjectID]
		}
		if !subjectMatches || !covers(grant.Permission, permission) {
			continue
		}
		if grant.Effect == EffectDeny {
			denied = true
		} else if grant.Effect == EffectAllow {
			allowed = true
		}
	}
	return allowed && !denied
}

// validTypeLocked parses the raw TypeConfig into the typed JudgeConfig and
// enforces the per-type contract (see judgeconfig.go).
func (s *Service) validTypeLocked(code string, config map[string]any) bool {
	definition, ok := s.types[code]
	if !ok || !definition.IsEnabled {
		return false
	}
	parsed, err := ParseJudgeConfig(config)
	if err != nil {
		return false
	}
	return ValidateJudgeConfig(code, parsed) == nil
}

// materializeTypeConfigLocked normalizes authored judge-config assets: every
// inline code asset is uploaded as a testdata file bound to the problem (so
// secret code never rides in revision JSON), and uploaded file ids must be
// testdata files of this same problem — assets-category files are
// downloadable by any authenticated user and must never carry secret code.
// Without a test asset store (unit fixtures) the config is stored verbatim.
func (s *Service) materializeTypeConfigLocked(actor uuid.UUID, slug string, raw map[string]any) (map[string]any, error) {
	config, err := ParseJudgeConfig(raw)
	if err != nil {
		return nil, ErrInvalidInput
	}
	if s.testAssetStore == nil {
		return cloneMap(raw), nil
	}
	materialize := func(asset *JudgeAsset) (*JudgeAsset, error) {
		if asset == nil {
			return nil, nil
		}
		stored, err := s.testAssetStore(actor, slug, Asset{Text: asset.Text, FileID: asset.FileID})
		if err != nil {
			return nil, err
		}
		return &JudgeAsset{FileID: stored.FileID}, nil
	}
	if config.Checker != nil {
		if config.Checker.Source, err = materialize(config.Checker.Source); err != nil {
			return nil, err
		}
	}
	if config.Interactor, err = materialize(config.Interactor); err != nil {
		return nil, err
	}
	if config.Communication != nil {
		if config.Communication.Harness, err = materialize(config.Communication.Harness); err != nil {
			return nil, err
		}

		for mode, value := range config.Communication.Interactors {
			if mode == config.Communication.Mode && config.Interactor != nil {
				config.Communication.Interactors[mode] = *config.Interactor
				continue
			}
			stored, err := materialize(&value)
			if err != nil {
				return nil, err
			}
			config.Communication.Interactors[mode] = *stored
		}
	}
	for i := range config.Headers {
		stored, err := materialize(&config.Headers[i].Source)
		if err != nil {
			return nil, err
		}
		config.Headers[i].Source = *stored
	}
	wraps := []*JudgeWrap{config.Wrap}
	if config.Communication != nil {
		wraps = append(wraps, config.Communication.Main, config.Communication.Partner)
	}
	for _, wrap := range wraps {
		if wrap == nil {
			continue
		}
		if wrap.Prepend, err = materialize(wrap.Prepend); err != nil {
			return nil, err
		}
		if wrap.Append, err = materialize(wrap.Append); err != nil {
			return nil, err
		}
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) primaryBankIDLocked() uuid.UUID {
	for _, bank := range s.banks {
		if bank.IsPrimary {
			return bank.ID
		}
	}
	return uuid.Nil
}

func pNotFound(p *storedProblem) error {
	if p == nil {
		return ErrNotFound
	}
	return ErrUnauthorized
}

func covers(granted, requested Permission) bool {
	if granted == requested {
		return true
	}
	return granted == PermissionManage || granted == PermissionEdit && requested == PermissionView
}

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,127}$`)

func validSlug(slug string) bool { return slugPattern.MatchString(slug) }

func validVisibility(v Visibility) bool {
	return v == VisibilityPublic || v == VisibilityUnlisted || v == VisibilityPrivate || v == VisibilityArchived
}

// MaxTimeLimitMS only prevents overflow when forming the 2*CPU wall duration.
const MaxTimeLimitMS = 4_611_686_018_427

func validLimits(timeLimit, memoryLimit int) bool {
	return timeLimit >= 100 && timeLimit <= MaxTimeLimitMS && memoryLimit >= 1024 && memoryLimit <= 8*1024*1024
}

// canonicalLocale normalizes user input to the stored locale codes
// ("en-us" → "en-US"); unknown codes return unchanged and fail validation.
func canonicalLocale(locale string) string {
	locale = strings.ToLower(strings.TrimSpace(locale))
	switch locale {
	case "zh-cn":
		return "zh-CN"
	case "en-us":
		return "en-US"
	}
	return locale
}

func validLocale(locale string) bool {
	return locale == "zh-CN" || locale == "en-US"
}

// validLanguage: 分支的语言提示要么为空（未指定），要么是受支持的 UI 语言。
func validLanguage(language string) bool {
	return language == "" || validLocale(language)
}

// validBranch: 分支名为自由文本（可含中文），但不含路径分隔符与控制字符，
// 长度 1..64（按 rune），同一修订内唯一（由 normalizeBranches 保证）。
func validBranch(branch string) bool {
	if branch == "" || utf8.RuneCountInString(branch) > 64 {
		return false
	}
	if strings.ContainsAny(branch, "/\\\x00") {
		return false
	}
	for _, r := range branch {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validRevisionReason(reason string) bool {
	return len(strings.TrimSpace(reason)) <= 2048
}

func normalizeRevisionReason(reason string) string {
	return strings.TrimSpace(reason)
}

func validSubject(subject SubjectKind) bool {
	return subject == SubjectUser || subject == SubjectTeam
}

func validPermission(permission Permission) bool {
	return permission == PermissionView || permission == PermissionEdit
}

func validEffect(effect Effect) bool { return effect == EffectAllow || effect == EffectDeny }

func cloneRevisionsDescending(in []Revision) []Revision {
	out := make([]Revision, len(in))
	for i, revision := range in {
		out[i] = cloneRevision(revision)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].RevisionNo > out[j].RevisionNo })
	return out
}

func cloneGroups(in []Group) []Group {
	out := make([]Group, len(in))
	copy(out, in)
	for i := range out {
		out[i].Cases = append([]Case(nil), in[i].Cases...)
		out[i].CheckerConfig = cloneMap(in[i].CheckerConfig)
		out[i].DependencyGroupIDs = append([]uuid.UUID(nil), in[i].DependencyGroupIDs...)
	}
	return out
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
