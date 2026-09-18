package problem

import (
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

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

type LocalizedContent struct {
	StatementMode string             `json:"statementMode,omitempty"`
	PDFFileID     *uuid.UUID         `json:"pdfFileId,omitempty"`
	Samples       []StatementSample  `json:"samples,omitempty"`
	Constraints   string             `json:"constraints,omitempty"`
	Sections      []StatementSection `json:"sections,omitempty"`

	Locale     string `json:"locale"`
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
	Locales       []LocalizedContent `json:"locales"`
	CreatedBy     uuid.UUID          `json:"createdBy"`
	Reason        string             `json:"reason,omitempty"`
	CreatedAt     time.Time          `json:"createdAt"`
	PublishedAt   *time.Time         `json:"publishedAt,omitempty"`
	State         State              `json:"state"`
}

type Problem struct {
	ID                uuid.UUID  `json:"id"`
	BankID            uuid.UUID  `json:"bankId"`
	DomainID          uuid.UUID  `json:"domainId"`
	IsGloballyExposed bool       `json:"isGloballyExposed"`
	Slug              string     `json:"slug"`
	OwnerID           uuid.UUID  `json:"ownerId"`
	CurrentRevisionID uuid.UUID  `json:"currentRevisionId"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
	DeletedAt         *time.Time `json:"deletedAt,omitempty"`
}

type ProblemSummary struct {
	Problem
	Bank            Bank     `json:"bank"`
	CurrentRevision Revision `json:"currentRevision"`
}

type ProblemDetail struct {
	ProblemSummary
	Revisions []Revision `json:"revisions"`
	Grants    []Grant    `json:"grants"`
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

	Locales       []LocalizedContent `json:"locales,omitempty"`
	Slug          string             `json:"slug"`
	BankID        *uuid.UUID         `json:"bankId,omitempty"`
	DomainID      uuid.UUID          `json:"domainId,omitempty"`
	Locale        string             `json:"locale"`
	Title         string             `json:"title"`
	Statement     string             `json:"statement,omitempty"`
	InputSpec     string             `json:"inputSpec,omitempty"`
	OutputSpec    string             `json:"outputSpec,omitempty"`
	TypeCode      string             `json:"typeCode"`
	TypeConfig    map[string]any     `json:"typeConfig,omitempty"`
	Visibility    Visibility         `json:"visibility"`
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
	Locales       *[]LocalizedContent `json:"locales,omitempty"`
	Reason        string              `json:"reason,omitempty"`
}

type Asset struct {
	Text   string    `json:"text,omitempty"`
	FileID uuid.UUID `json:"fileId,omitempty"`
}

func (a Asset) present() bool { return strings.TrimSpace(a.Text) != "" || a.FileID != uuid.Nil }

type Case struct {
	ID             uuid.UUID      `json:"id"`
	TestdataID     uuid.UUID      `json:"testdataRevisionId"`
	GroupID        uuid.UUID      `json:"groupId"`
	Ordinal        int            `json:"ordinal"`
	Type           string         `json:"type"`
	Input          Asset          `json:"input,omitempty"`
	ExpectedOutput Asset          `json:"expectedOutput,omitempty"`
	Weight         float64        `json:"weight"`
	Config         map[string]any `json:"config,omitempty"`
}

type Group struct {
	ID          uuid.UUID `json:"id"`
	TestdataID  uuid.UUID `json:"testdataRevisionId"`
	Name        string    `json:"name"`
	Ordinal     int       `json:"ordinal"`
	ScoreWeight float64   `json:"scoreWeight"`
	// ScoringType aggregates case scores into the subtask score: sum adds
	// every case, group_min takes the minimum (all-or-nothing for binary
	// per-case scores).  Empty defaults to sum.
	ScoringType       string         `json:"scoringType,omitempty"`
	DependencyGroupID uuid.UUID      `json:"dependencyGroupId,omitempty"`
	CheckerConfig     map[string]any `json:"checkerConfig,omitempty"`
	Cases             []Case         `json:"cases"`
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

type CaseInput struct {
	Type           string         `json:"type"`
	Input          Asset          `json:"input,omitempty"`
	ExpectedOutput Asset          `json:"expectedOutput,omitempty"`
	Weight         *float64       `json:"weight,omitempty"`
	Config         map[string]any `json:"config,omitempty"`
	Reason         string         `json:"reason,omitempty"`
}

type GroupInput struct {
	Name                string         `json:"name"`
	Ordinal             *int           `json:"ordinal,omitempty"`
	ScoreWeight         *float64       `json:"scoreWeight,omitempty"`
	ScoringType         string         `json:"scoringType,omitempty"`
	DependencyGroupName string         `json:"dependencyGroupName,omitempty"`
	CheckerConfig       map[string]any `json:"checkerConfig,omitempty"`
	Cases               []CaseInput    `json:"cases,omitempty"`
	Reason              string         `json:"reason,omitempty"`
}

type TestDataInput struct {
	ProblemRevisionID *uuid.UUID   `json:"problemRevisionId,omitempty"`
	Groups            []GroupInput `json:"groups"`
	Reason            string       `json:"reason,omitempty"`
}

type TestDataPatch struct {
	Groups *[]GroupInput `json:"groups,omitempty"`
	Reason string        `json:"reason,omitempty"`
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
	revisions []Revision
	grants    []Grant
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
	identities      IdentityDirectory
	domains         DomainPermissions
}

func NewService(identities ...IdentityDirectory) *Service {
	mainBank := Bank{
		ID: uuid.New(), Slug: "main", DisplayName: "Main local problem bank",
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]TypeDefinition, 0, len(s.typeOrder))
	for _, code := range s.typeOrder {
		out = append(out, s.types[code])
	}
	return out
}

func (s *Service) IntegrityIssues() []IntegrityIssue {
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
}

func (s *Service) ListProblems(actor uuid.UUID, filter ...ListFilter) []ProblemSummary {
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
		if f.DomainID != nil && !problemInDomainScope(p, *f.DomainID) {
			continue
		}
		if f.OwnerID != uuid.Nil && p.OwnerID != f.OwnerID {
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
	localized := input.Locales
	if localized == nil {
		localized = []LocalizedContent{{Locale: input.Locale, Title: input.Title, Statement: input.Statement, InputSpec: input.InputSpec, OutputSpec: input.OutputSpec,
			StatementMode: input.StatementMode, PDFFileID: input.PDFFileID, Samples: input.Samples, Constraints: input.Constraints, Sections: input.Sections}}
	} else if input.Locale != "" || input.Title != "" || input.Statement != "" || input.InputSpec != "" || input.OutputSpec != "" || input.StatementMode != "" || input.PDFFileID != nil || len(input.Samples) > 0 || input.Constraints != "" || len(input.Sections) > 0 {
		return ProblemDetail{}, ErrInvalidInput
	}
	locales, err := s.normalizeLocales(localized)
	if err != nil {
		return ProblemDetail{}, err
	}
	now := time.Now().UTC()
	p := &storedProblem{Problem: Problem{
		ID: uuid.New(), BankID: bank.ID, DomainID: input.DomainID, Slug: input.Slug, OwnerID: actor,
		CreatedAt: now, UpdatedAt: now,
	}}
	revision := Revision{
		ID: uuid.New(), ProblemID: p.ID, RevisionNo: 1, Visibility: input.Visibility,
		TypeCode: input.TypeCode, TypeConfig: cloneMap(input.TypeConfig),
		TimeLimitMS: input.TimeLimitMS, MemoryLimitKB: input.MemoryLimitKB,
		Locales:   locales,
		CreatedBy: actor, Reason: normalizeRevisionReason(input.Reason), CreatedAt: now, State: StateDraft,
	}
	p.revisions = append(p.revisions, revision)
	p.CurrentRevisionID = revision.ID
	s.problems[p.ID] = p
	s.problemsBySlug[p.Slug] = p.ID
	return s.detailLocked(p), nil
}

func (s *Service) Problem(actor uuid.UUID, slug string) (ProblemDetail, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canReadLocked(actor, p) {
		return ProblemDetail{}, ErrNotFound
	}
	return s.detailLocked(p), nil
}

// ReaderProblem is the HTTP-facing read: same visibility rule as Problem,
// but actors without edit rights receive the SubmissionConfig projection
// instead of the full typeConfig (secret checker/interactor/harness/header/
// wrap assets never leave the service for readers).  Internal pipelines
// (judge, grants) keep using Problem for the full configuration.
func (s *Service) ReaderProblem(actor uuid.UUID, slug string) (ProblemDetail, error) {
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil {
		return ProblemDetail{}, ErrNotFound
	}
	return s.readerDetailLocked(actor, p), nil
}

// readerDetailLocked projects every revision's typeConfig for non-editors.
func (s *Service) readerDetailLocked(actor uuid.UUID, p *storedProblem) ProblemDetail {
	detail := s.detailLocked(p)
	if s.canLocked(actor, p, PermissionEdit) {
		return detail
	}
	detail.CurrentRevision.TypeConfig = projectedTypeConfig(detail.CurrentRevision.TypeConfig)
	for i := range detail.Revisions {
		detail.Revisions[i].TypeConfig = projectedTypeConfig(detail.Revisions[i].TypeConfig)
	}
	return detail
}

// ReaderRevisions is the projection counterpart of Revisions.
func (s *Service) ReaderRevisions(actor uuid.UUID, slug string) ([]Revision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canReadLocked(actor, p) {
		return nil, ErrNotFound
	}
	revisions := cloneRevisionsDescending(p.revisions)
	if !s.canLocked(actor, p, PermissionEdit) {
		for i := range revisions {
			revisions[i].TypeConfig = projectedTypeConfig(revisions[i].TypeConfig)
		}
	}
	return revisions, nil
}

// SystemProblem returns the problem without actor visibility filtering.  It
// is reserved for backend evaluators (the contest temporary-privilege
// bypass) that have already made their own authorization decision; it never
// serves user-facing requests directly.
func (s *Service) SystemProblem(slug string) (ProblemDetail, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil {
		return ProblemDetail{}, ErrNotFound
	}
	return s.detailLocked(p), nil
}

func (s *Service) UpdateProblem(actor uuid.UUID, slug string, update ProblemUpdate) (ProblemDetail, error) {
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
	now := time.Now().UTC()
	next := Revision{
		ID: uuid.New(), ProblemID: p.ID, RevisionNo: len(p.revisions) + 1, Visibility: current.Visibility,
		TypeCode: current.TypeCode, TypeConfig: cloneMap(current.TypeConfig),
		TimeLimitMS: current.TimeLimitMS, MemoryLimitKB: current.MemoryLimitKB,
		Locales: cloneLocales(current.Locales), CreatedBy: actor,
		Reason: normalizeRevisionReason(update.Reason), CreatedAt: now, State: current.State,
	}
	if current.State == StateActive {
		next.PublishedAt = &now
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
	if update.Locales != nil {
		next.Locales = cloneLocales(*update.Locales)
	}
	if !validVisibility(next.Visibility) || !s.validTypeLocked(next.TypeCode, next.TypeConfig) ||
		!validLimits(next.TimeLimitMS, next.MemoryLimitKB) ||
		!validRevisionReason(update.Reason) {
		return ProblemDetail{}, ErrInvalidInput
	}
	locales, err := s.normalizeLocales(next.Locales)
	if err != nil {
		return ProblemDetail{}, err
	}
	next.Locales = locales
	return s.commitRevisionLocked(p, next)
}

func (s *Service) DeleteProblem(actor uuid.UUID, slug, reason string) error {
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
	current.Locales = cloneLocales(current.Locales)
	current.TypeConfig = cloneMap(current.TypeConfig)
	if _, err := s.commitRevisionLocked(p, current); err != nil {
		return err
	}
	p.DeletedAt = &now
	p.UpdatedAt = now
	return nil
}

func (s *Service) RestoreProblem(actor uuid.UUID, slug, reason string) (ProblemDetail, error) {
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
	now := time.Now().UTC()
	source.ID = uuid.New()
	source.RevisionNo = len(p.revisions) + 1
	source.CreatedBy = actor
	source.Reason = normalizeRevisionReason(reason)
	source.CreatedAt = now
	source.State = StateActive
	source.PublishedAt = &now
	source.Locales = cloneLocales(source.Locales)
	source.TypeConfig = cloneMap(source.TypeConfig)
	if _, err := s.commitRevisionLocked(p, source); err != nil {
		return ProblemDetail{}, err
	}
	p.DeletedAt = nil
	p.UpdatedAt = now
	return s.detailLocked(p), nil
}

func (s *Service) Revisions(actor uuid.UUID, slug string) ([]Revision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canReadLocked(actor, p) {
		return nil, ErrNotFound
	}
	return cloneRevisionsDescending(p.revisions), nil
}

func (s *Service) RestoreRevision(actor uuid.UUID, slug string, revisionID uuid.UUID, reason string) (ProblemDetail, error) {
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
			next.ID = uuid.New()
			next.RevisionNo = len(p.revisions) + 1
			next.CreatedBy = actor
			next.Reason = normalizeRevisionReason(reason)
			next.CreatedAt = time.Now().UTC()
			next.PublishedAt = &next.CreatedAt
			next.State = StateActive
			next.Locales = cloneLocales(old.Locales)
			next.TypeConfig = cloneMap(old.TypeConfig)
			return s.commitRevisionLocked(p, next)
		}
	}
	return ProblemDetail{}, ErrNotFound
}

func (s *Service) PublishRevision(actor uuid.UUID, slug string, revisionID uuid.UUID, reason string) (ProblemDetail, error) {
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
		next.ID = uuid.New()
		next.RevisionNo = len(p.revisions) + 1
		next.CreatedBy = actor
		next.Reason = normalizeRevisionReason(reason)
		next.CreatedAt = now
		next.PublishedAt = &now
		next.State = StateActive
		next.Locales = cloneLocales(old.Locales)
		next.TypeConfig = cloneMap(old.TypeConfig)
		return s.commitRevisionLocked(p, next)
	}
	return ProblemDetail{}, ErrNotFound
}

func (s *Service) Locales(actor uuid.UUID, slug string) ([]LocalizedContent, error) {
	detail, err := s.Problem(actor, slug)
	if err != nil {
		return nil, err
	}
	return detail.CurrentRevision.Locales, nil
}

func (s *Service) PutLocale(actor uuid.UUID, slug string, locale string, content LocalizedContent, reason string) (ProblemDetail, error) {
	if !validRevisionReason(reason) || !validLocale(locale) || !validLocale(content.Locale) || locale != content.Locale {
		return ProblemDetail{}, ErrInvalidInput
	}
	content.Locale = locale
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
	locales := cloneLocales(current.Locales)
	found := false
	for i := range locales {
		if locales[i].Locale == content.Locale {
			locales[i] = content
			found = true
		}
	}
	if !found {
		locales = append(locales, content)
	}
	return s.updateProblemLocked(actor, p, ProblemUpdate{Locales: &locales, Reason: reason})
}

func (s *Service) DeleteLocale(actor uuid.UUID, slug string, locale, reason string) (ProblemDetail, error) {
	if !validRevisionReason(reason) || !validLocale(locale) {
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
	locales := cloneLocales(current.Locales)
	filtered := locales[:0]
	for _, item := range locales {
		if item.Locale != locale {
			filtered = append(filtered, item)
		}
	}
	if len(filtered) == 0 || len(filtered) == len(locales) {
		return ProblemDetail{}, ErrInvalidInput
	}
	return s.updateProblemLocked(actor, p, ProblemUpdate{Locales: &filtered, Reason: reason})
}

func (s *Service) TestDataRevisions(actor uuid.UUID, slug string) ([]TestDataRevision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canReadLocked(actor, p) {
		return nil, ErrNotFound
	}
	ids := s.problemTestData[p.ID]
	out := make([]TestDataRevision, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.testdata[id])
	}
	return out, nil
}

func (s *Service) CreateTestData(actor uuid.UUID, slug string, input TestDataInput) (TestDataRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canLocked(actor, p, PermissionEdit) {
		return TestDataRevision{}, ErrNotFound
	}
	problemRevision := p.Current()
	if input.ProblemRevisionID != nil && *input.ProblemRevisionID != uuid.Nil {
		problemRevision = Revision{}
		for _, item := range p.revisions {
			if item.ID == *input.ProblemRevisionID {
				problemRevision = item
				break
			}
		}
		if problemRevision.ID == uuid.Nil {
			return TestDataRevision{}, ErrNotFound
		}
	}
	created, err := s.createTestDataLocked(actor, p, problemRevision.ID, input.Groups, input.Reason)
	if err != nil {
		return TestDataRevision{}, err
	}
	return created, nil
}

func (s *Service) TestDataRevision(actor uuid.UUID, slug, id string) (TestDataRevision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, revisionID, ok := s.testdataContextLocked(slug, id)
	if !ok || !s.canReadLocked(actor, p) {
		return TestDataRevision{}, ErrNotFound
	}
	return s.testdata[revisionID], nil
}
func (s *Service) LatestPublishedTestData(actor uuid.UUID, slug string) (TestDataRevision, error) {
	items, err := s.TestDataRevisions(actor, slug)
	if err != nil {
		return TestDataRevision{}, err
	}
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].PublishedAt != nil {
			return items[i], nil
		}
	}
	return TestDataRevision{}, ErrNotFound
}

// SystemLatestPublishedTestData is the SystemProblem counterpart for the
// judge pipeline: no actor visibility filter, same published-revision rule.
func (s *Service) SystemLatestPublishedTestData(slug string) (TestDataRevision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil {
		return TestDataRevision{}, ErrNotFound
	}
	for i := len(s.problemTestData[p.ID]) - 1; i >= 0; i-- {
		revision := s.testdata[s.problemTestData[p.ID][i]]
		if revision.PublishedAt != nil {
			return revision, nil
		}
	}
	return TestDataRevision{}, ErrNotFound
}

func (s *Service) Can(actor uuid.UUID, slug string, permission Permission) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	return p != nil && s.canLocked(actor, p, permission)
}

func (s *Service) CanManage(actor uuid.UUID, slug string) bool {
	return s.Can(actor, slug, PermissionManage)
}

func (s *Service) PatchTestData(actor uuid.UUID, slug, id string, patch TestDataPatch) (TestDataRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, oldID, ok := s.testdataContextLocked(slug, id)
	if !ok || !s.canLocked(actor, p, PermissionEdit) {
		return TestDataRevision{}, ErrNotFound
	}
	old := s.testdata[oldID]
	groups := groupInputsFromGroups(old.Groups)
	if patch.Groups != nil {
		groups = *patch.Groups
	}
	created, err := s.createTestDataLocked(actor, p, old.ProblemRevisionID, groups, patch.Reason)
	if err != nil {
		return TestDataRevision{}, err
	}
	created.SourceRevisionID = old.ID
	s.testdata[created.ID] = created
	return created, nil
}

func (s *Service) PublishTestData(actor uuid.UUID, slug, id, reason string) (TestDataRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, revisionID, ok := s.testdataContextLocked(slug, id)
	if !ok || !s.canLocked(actor, p, PermissionEdit) {
		return TestDataRevision{}, ErrNotFound
	}
	old := s.testdata[revisionID]
	if old.PublishedAt != nil {
		return old, nil
	}
	created, err := s.createTestDataLocked(actor, p, old.ProblemRevisionID, groupInputsFromGroups(old.Groups), reason)
	if err != nil {
		return TestDataRevision{}, err
	}
	now := time.Now().UTC()
	created.SourceRevisionID = old.ID
	created.PublishedAt = &now
	s.testdata[created.ID] = created
	return created, nil
}

func (s *Service) AddGroup(actor uuid.UUID, slug, testdataID string, input GroupInput) (TestDataRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, oldID, ok := s.testdataContextLocked(slug, testdataID)
	if !ok || !s.canLocked(actor, p, PermissionEdit) {
		return TestDataRevision{}, ErrNotFound
	}
	old := s.testdata[oldID]
	groups := append(groupInputsFromGroups(old.Groups), input)
	created, err := s.createTestDataLocked(actor, p, old.ProblemRevisionID, groups, input.Reason)
	if err != nil {
		return TestDataRevision{}, err
	}
	created.SourceRevisionID = old.ID
	s.testdata[created.ID] = created
	return created, nil
}

func (s *Service) AddCase(actor uuid.UUID, slug, testdataID, groupID string, input CaseInput) (TestDataRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, oldID, ok := s.testdataContextLocked(slug, testdataID)
	if !ok || !s.canLocked(actor, p, PermissionEdit) {
		return TestDataRevision{}, ErrNotFound
	}
	old := s.testdata[oldID]
	groups := groupInputsFromGroups(old.Groups)
	found := false
	for i := range groups {
		if old.Groups[i].ID.String() == strings.TrimSpace(groupID) {
			groups[i].Cases = append(groups[i].Cases, input)
			found = true
			break
		}
	}
	if !found {
		return TestDataRevision{}, ErrNotFound
	}
	created, err := s.createTestDataLocked(actor, p, old.ProblemRevisionID, groups, input.Reason)
	if err != nil {
		return TestDataRevision{}, err
	}
	created.SourceRevisionID = old.ID
	s.testdata[created.ID] = created
	return created, nil
}

func (s *Service) UpdateCase(actor uuid.UUID, caseID string, input CaseInput) (TestDataRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldID uuid.UUID
	var groupIndex, caseIndex int
	for id := range s.testdata {
		for gi, group := range s.testdata[id].Groups {
			for ci, c := range group.Cases {
				if c.ID.String() == strings.TrimSpace(caseID) {
					oldID, groupIndex, caseIndex = id, gi, ci
				}
			}
		}
	}
	if oldID == uuid.Nil {
		return TestDataRevision{}, ErrNotFound
	}
	old := s.testdata[oldID]
	p := s.problems[old.ProblemID]
	if p == nil || !s.canLocked(actor, p, PermissionEdit) {
		return TestDataRevision{}, ErrNotFound
	}
	groups := groupInputsFromGroups(old.Groups)
	groups[groupIndex].Cases[caseIndex].Type = input.Type
	groups[groupIndex].Cases[caseIndex].Input = input.Input
	groups[groupIndex].Cases[caseIndex].ExpectedOutput = input.ExpectedOutput
	groups[groupIndex].Cases[caseIndex].Weight = input.Weight
	groups[groupIndex].Cases[caseIndex].Config = cloneMap(input.Config)
	created, err := s.createTestDataLocked(actor, p, old.ProblemRevisionID, groups, input.Reason)
	if err != nil {
		return TestDataRevision{}, err
	}
	created.SourceRevisionID = old.ID
	s.testdata[created.ID] = created
	return created, nil
}

func (s *Service) DeleteCase(actor uuid.UUID, caseID, reason string) (TestDataRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldID uuid.UUID
	var groupIndex, caseIndex int
	for id := range s.testdata {
		for gi, group := range s.testdata[id].Groups {
			for ci, c := range group.Cases {
				if c.ID.String() == strings.TrimSpace(caseID) {
					oldID, groupIndex, caseIndex = id, gi, ci
				}
			}
		}
	}
	if oldID == uuid.Nil {
		return TestDataRevision{}, ErrNotFound
	}
	old := s.testdata[oldID]
	p := s.problems[old.ProblemID]
	if p == nil || !s.canLocked(actor, p, PermissionEdit) {
		return TestDataRevision{}, ErrNotFound
	}
	groups := groupInputsFromGroups(old.Groups)
	groups[groupIndex].Cases = append(groups[groupIndex].Cases[:caseIndex], groups[groupIndex].Cases[caseIndex+1:]...)
	created, err := s.createTestDataLocked(actor, p, old.ProblemRevisionID, groups, reason)
	if err != nil {
		return TestDataRevision{}, err
	}
	created.SourceRevisionID = old.ID
	s.testdata[created.ID] = created
	return created, nil
}

func (s *Service) Grants(actor uuid.UUID, slug string) ([]Grant, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || !s.canLocked(actor, p, PermissionManage) {
		return nil, ErrNotFound
	}
	return append([]Grant(nil), p.grants...), nil
}

func (s *Service) CreateGrant(actor uuid.UUID, slug string, input GrantInput) ([]Grant, error) {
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

func (s *Service) createTestDataLocked(actor uuid.UUID, p *storedProblem, problemRevisionID uuid.UUID, groups []GroupInput, reason string) (TestDataRevision, error) {
	if !validRevisionReason(reason) {
		return TestDataRevision{}, ErrInvalidInput
	}
	problemRevision, ok := p.revisionByID(problemRevisionID)
	if !ok || !s.validTypeLocked(problemRevision.TypeCode, problemRevision.TypeConfig) {
		return TestDataRevision{}, ErrInvalidInput
	}
	revision := TestDataRevision{
		ID: uuid.New(), ProblemID: p.ID, ProblemRevisionID: problemRevisionID,
		RevisionNo: len(s.problemTestData[p.ID]) + 1, CreatedBy: actor,
		Reason: normalizeRevisionReason(reason), CreatedAt: time.Now().UTC(),
	}
	seenGroups := map[string]uuid.UUID{}
	for gi, input := range groups {
		input.Name = strings.TrimSpace(input.Name)
		if input.Name == "" {
			return TestDataRevision{}, ErrInvalidInput
		}
		if _, duplicate := seenGroups[input.Name]; duplicate {
			return TestDataRevision{}, ErrInvalidInput
		}
		group := Group{
			ID: uuid.New(), TestdataID: revision.ID, Name: input.Name, Ordinal: gi + 1,
			ScoreWeight: 1, CheckerConfig: cloneMap(input.CheckerConfig),
		}
		if input.Ordinal != nil {
			group.Ordinal = *input.Ordinal
		}
		if input.ScoreWeight != nil {
			group.ScoreWeight = *input.ScoreWeight
		}
		switch strings.TrimSpace(input.ScoringType) {
		case "":
			group.ScoringType = "sum"
		case "sum", "group_min":
			group.ScoringType = strings.TrimSpace(input.ScoringType)
		default:
			return TestDataRevision{}, ErrInvalidInput
		}
		if group.Ordinal < 0 || group.ScoreWeight <= 0 {
			return TestDataRevision{}, ErrInvalidInput
		}
		if input.DependencyGroupName != "" {
			dependency, ok := seenGroups[input.DependencyGroupName]
			if !ok {
				return TestDataRevision{}, ErrInvalidInput
			}
			group.DependencyGroupID = dependency
		}
		for ci, caseInput := range input.Cases {
			c, err := s.buildCaseLocked(revision.ID, group.ID, ci+1, problemRevision.TypeCode, caseInput)
			if err != nil {
				return TestDataRevision{}, err
			}
			if s.testAssetStore != nil {
				c.Input, err = s.testAssetStore(actor, p.Slug, c.Input)
				if err != nil {
					return TestDataRevision{}, err
				}
				c.ExpectedOutput, err = s.testAssetStore(actor, p.Slug, c.ExpectedOutput)
				if err != nil {
					return TestDataRevision{}, err
				}
			}
			group.Cases = append(group.Cases, c)
		}
		revision.Groups = append(revision.Groups, group)
		seenGroups[group.Name] = group.ID
	}
	s.testdata[revision.ID] = revision
	s.problemTestData[p.ID] = append(s.problemTestData[p.ID], revision.ID)
	return revision, nil
}

func (s *Service) buildCaseLocked(testdataID, groupID uuid.UUID, ordinal int, problemType string, input CaseInput) (Case, error) {
	if input.Type == "" {
		input.Type = problemType
	}
	if !s.validCaseForTypeLocked(problemType, input) {
		return Case{}, ErrInvalidInput
	}
	weight := 1.0
	if input.Weight != nil {
		weight = *input.Weight
	}
	if weight <= 0 {
		return Case{}, ErrInvalidInput
	}
	return Case{
		ID: uuid.New(), TestdataID: testdataID, GroupID: groupID, Ordinal: ordinal,
		Type: input.Type, Input: input.Input, ExpectedOutput: input.ExpectedOutput,
		Weight: weight, Config: cloneMap(input.Config),
	}, nil
}

func (s *Service) validCaseForTypeLocked(problemType string, input CaseInput) bool {
	if input.Type != problemType {
		return false
	}
	switch problemType {
	case "traditional":
		return input.Input.present() && input.ExpectedOutput.present()
	case "output_only":
		return !input.Input.present() && input.ExpectedOutput.present()
	case "interactive", "communication":
		return true
	default:
		return false
	}
}

func (s *Service) testdataContextLocked(slug, id string) (*storedProblem, uuid.UUID, bool) {
	p := s.problemBySlugLocked(slug)
	if p == nil {
		return nil, uuid.Nil, false
	}
	revisionID, err := uuid.Parse(strings.TrimSpace(id))
	if err != nil {
		return nil, uuid.Nil, false
	}
	if _, ok := s.testdata[revisionID]; !ok || s.testdata[revisionID].ProblemID != p.ID {
		return nil, uuid.Nil, false
	}
	return p, revisionID, true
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
	return ProblemSummary{Problem: p.Problem, Bank: s.banks[p.BankID], CurrentRevision: cloneRevision(p.Current())}
}

func (s *Service) detailLocked(p *storedProblem) ProblemDetail {
	return ProblemDetail{
		ProblemSummary: s.summaryLocked(p), Revisions: cloneRevisionsDescending(p.revisions),
		Grants: append(make([]Grant, 0, len(p.grants)), p.grants...),
	}
}

func (s *Service) commitRevisionLocked(p *storedProblem, revision Revision) (ProblemDetail, error) {
	// This operation is the in-memory transaction boundary: both fields are
	// mutated together while the service write lock is held. A real ID is
	// allocated before the current pointer can reference it.
	if revision.ID == uuid.Nil || revision.ProblemID != p.ID || revision.RevisionNo != len(p.revisions)+1 {
		return ProblemDetail{}, ErrInvalidCurrentRevision
	}
	p.revisions = append(p.revisions, revision)
	p.CurrentRevisionID = revision.ID
	p.UpdatedAt = revision.CreatedAt
	return s.detailLocked(p), nil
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
	return s.detailLocked(p), nil
}

func (s *Service) canLocked(actor uuid.UUID, p *storedProblem, permission Permission) bool {
	if actor == uuid.Nil {
		return false
	}
	if actor == p.OwnerID || s.identities != nil && s.identities.IsAdmin(actor) {
		return true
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
	}
	for i := range config.Headers {
		stored, err := materialize(&config.Headers[i].Source)
		if err != nil {
			return nil, err
		}
		config.Headers[i].Source = *stored
	}
	if config.Wrap != nil {
		if config.Wrap.Prepend, err = materialize(config.Wrap.Prepend); err != nil {
			return nil, err
		}
		if config.Wrap.Append, err = materialize(config.Wrap.Append); err != nil {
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

func validLimits(timeLimit, memoryLimit int) bool {
	return timeLimit >= 100 && timeLimit <= 60000 && memoryLimit >= 1024 && memoryLimit <= 8*1024*1024
}

func validLocale(locale string) bool {
	return locale == "zh-CN" || locale == "en-US"
}

func validRevisionReason(reason string) bool {
	return len(strings.TrimSpace(reason)) <= 2048
}

func normalizeRevisionReason(reason string) string {
	return strings.TrimSpace(reason)
}

func validSubject(subject SubjectKind) bool {
	return subject == SubjectUser || subject == SubjectTeam || subject == SubjectWorkspaceRole || subject == SubjectSystemRole
}

func validPermission(permission Permission) bool {
	return permission == PermissionView || permission == PermissionEdit || permission == PermissionManage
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

func groupInputsFromGroups(in []Group) []GroupInput {
	out := make([]GroupInput, len(in))
	for i, group := range in {
		ordinal := group.Ordinal
		weight := group.ScoreWeight
		scoringType := group.ScoringType
		out[i] = GroupInput{
			Name: group.Name, Ordinal: &ordinal, ScoreWeight: &weight,
			ScoringType:   scoringType,
			CheckerConfig: cloneMap(group.CheckerConfig),
		}
		for _, c := range group.Cases {
			caseWeight := c.Weight
			out[i].Cases = append(out[i].Cases, CaseInput{
				Type: c.Type, Input: c.Input, ExpectedOutput: c.ExpectedOutput,
				Weight: &caseWeight, Config: cloneMap(c.Config),
			})
		}
		if group.DependencyGroupID != uuid.Nil {
			for _, dependency := range in {
				if dependency.ID == group.DependencyGroupID {
					out[i].DependencyGroupName = dependency.Name
				}
			}
		}
	}
	return out
}

func cloneGroups(in []Group) []Group {
	out := make([]Group, len(in))
	copy(out, in)
	for i := range out {
		out[i].Cases = append([]Case(nil), in[i].Cases...)
		out[i].CheckerConfig = cloneMap(in[i].CheckerConfig)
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
