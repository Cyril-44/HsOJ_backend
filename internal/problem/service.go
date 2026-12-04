package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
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
	Reason      string         `json:"reason,omitempty"`
}

type BankUpdateInput struct {
	DisplayName *string `json:"displayName,omitempty"`
	IsEnabled   *bool   `json:"isEnabled,omitempty"`
	Reason      string  `json:"reason"`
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
	TestdataID     uuid.UUID          `json:"testdataRevisionId,omitempty"`
	FileManifestID uuid.UUID          `json:"fileManifestId,omitempty"`
	Action         string             `json:"action"`
	OperationID    uuid.UUID          `json:"operationId"`
	ID             uuid.UUID          `json:"id"`
	ProblemID      uuid.UUID          `json:"problemId"`
	RevisionNo     int                `json:"revisionNo"`
	TypeCode       string             `json:"typeCode"`
	TypeConfig     map[string]any     `json:"typeConfig"`
	TimeLimitMS    int                `json:"timeLimitMs"`
	MemoryLimitKB  int                `json:"memoryLimitKb"`
	Branches       []LocalizedContent `json:"branches"`
	CreatedBy      uuid.UUID          `json:"createdBy"`
	Reason         string             `json:"reason,omitempty"`
	CreatedAt      time.Time          `json:"createdAt"`
	PublishedAt    *time.Time         `json:"publishedAt,omitempty"`
	State          State              `json:"state"`
	metadata       *revisionMetadata
}

type Problem struct {
	PublishedRevisionID uuid.UUID      `json:"publishedRevisionId,omitempty"`
	AccessSummary       *AccessSummary `json:"accessSummary,omitempty"`
	ID                  uuid.UUID      `json:"id"`
	BankID              uuid.UUID      `json:"bankId"`

	Slug              string    `json:"slug"`
	OwnerID           uuid.UUID `json:"ownerId"`
	CurrentRevisionID uuid.UUID `json:"currentRevisionId"`
	// Draft metadata, snapshotted privately alongside each revision. Tags
	// serialize explicitly (possibly empty) so clients can distinguish
	// "no tags" from an old build.  MetaUpdatedBy records the operating
	// user. Reader views use the last published metadata snapshot.
	Tags          []string   `json:"tags"`
	Difficulty    Difficulty `json:"difficulty,omitempty"`
	MetaUpdatedBy uuid.UUID  `json:"metaUpdatedBy,omitzero"`
	MetaUpdatedAt time.Time  `json:"metaUpdatedAt,omitzero"`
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
	Grants        []GrantInput       `json:"grants,omitempty"`
	StatementMode string             `json:"statementMode,omitempty"`
	PDFFileID     *uuid.UUID         `json:"pdfFileId,omitempty"`
	Samples       []StatementSample  `json:"samples,omitempty"`
	Constraints   string             `json:"constraints,omitempty"`
	Sections      []StatementSection `json:"sections,omitempty"`

	Branches      []LocalizedContent `json:"branches,omitempty"`
	Slug          string             `json:"slug"`
	BankID        *uuid.UUID         `json:"bankId,omitempty"`
	Branch        string             `json:"branch,omitempty"`
	Title         string             `json:"title,omitempty"`
	Statement     string             `json:"statement,omitempty"`
	InputSpec     string             `json:"inputSpec,omitempty"`
	OutputSpec    string             `json:"outputSpec,omitempty"`
	TypeCode      string             `json:"typeCode"`
	TypeConfig    map[string]any     `json:"typeConfig,omitempty"`
	Tags          []string           `json:"tags,omitempty"`
	Difficulty    *Difficulty        `json:"difficulty,omitempty"`
	Languages     []ProblemLanguage  `json:"languages,omitempty"`
	TimeLimitMS   int                `json:"timeLimitMs"`
	MemoryLimitKB int                `json:"memoryLimitKb"`
	Reason        string             `json:"reason,omitempty"`
}

type ProblemUpdate struct {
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
	SubjectUser     SubjectKind = "user"
	SubjectTeam     SubjectKind = "team"
	SubjectSitewide SubjectKind = "sitewide"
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
	TeamRoles  []teamModel.Role `json:"teamRoles,omitempty"`
	ID         uuid.UUID        `json:"id"`
	ProblemID  uuid.UUID        `json:"problemId"`
	Subject    SubjectKind      `json:"subjectKind"`
	SubjectID  uuid.UUID        `json:"-"`
	Permission Permission       `json:"permission"`
	Effect     Effect           `json:"effect"`
	ExpiresAt  *time.Time       `json:"expiresAt,omitempty"`
	CreatedBy  uuid.UUID        `json:"createdBy"`
	CreatedAt  time.Time        `json:"createdAt"`
}

func (g Grant) MarshalJSON() ([]byte, error) {
	type view struct {
		TeamRoles  []teamModel.Role `json:"teamRoles,omitempty"`
		ID         uuid.UUID        `json:"id"`
		ProblemID  uuid.UUID        `json:"problemId"`
		Subject    SubjectKind      `json:"subjectKind"`
		SubjectID  *uuid.UUID       `json:"subjectId,omitempty"`
		Permission Permission       `json:"permission"`
		Effect     Effect           `json:"effect"`
		ExpiresAt  *time.Time       `json:"expiresAt,omitempty"`
		CreatedBy  uuid.UUID        `json:"createdBy"`
		CreatedAt  time.Time        `json:"createdAt"`
	}
	var subjectID *uuid.UUID
	if g.Subject != SubjectSitewide {
		id := g.SubjectID
		subjectID = &id
	}
	roles := g.TeamRoles
	if g.Subject != SubjectTeam {
		roles = nil
	}
	return json.Marshal(view{TeamRoles: roles, ID: g.ID, ProblemID: g.ProblemID, Subject: g.Subject, SubjectID: subjectID, Permission: g.Permission, Effect: g.Effect, ExpiresAt: g.ExpiresAt, CreatedBy: g.CreatedBy, CreatedAt: g.CreatedAt})
}

func (g *Grant) UnmarshalJSON(data []byte) error {
	var value struct {
		TeamRoles  []teamModel.Role `json:"teamRoles"`
		ID         uuid.UUID        `json:"id"`
		ProblemID  uuid.UUID        `json:"problemId"`
		Subject    SubjectKind      `json:"subjectKind"`
		SubjectID  *uuid.UUID       `json:"subjectId"`
		Permission Permission       `json:"permission"`
		Effect     Effect           `json:"effect"`
		ExpiresAt  *time.Time       `json:"expiresAt"`
		CreatedBy  uuid.UUID        `json:"createdBy"`
		CreatedAt  time.Time        `json:"createdAt"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	g.TeamRoles = value.TeamRoles
	g.ID = value.ID
	g.ProblemID = value.ProblemID
	g.Subject = value.Subject
	g.SubjectID = uuid.Nil
	if value.SubjectID != nil {
		g.SubjectID = *value.SubjectID
	}
	g.Permission = value.Permission
	g.Effect = value.Effect
	g.ExpiresAt = value.ExpiresAt
	g.CreatedBy = value.CreatedBy
	g.CreatedAt = value.CreatedAt
	return nil
}

type GrantInput struct {
	TeamRoles  []teamModel.Role `json:"teamRoles,omitempty"`
	Subject    SubjectKind      `json:"subjectKind"`
	SubjectID  uuid.UUID        `json:"subjectId,omitempty"`
	Permission Permission       `json:"permission"`
	Effect     Effect           `json:"effect"`
	ExpiresAt  *time.Time       `json:"expiresAt,omitempty"`
	Reason     string           `json:"reason,omitempty"`
}

type storedProblem struct {
	aclRevisionID            uuid.UUID
	testdataDownloadsEnabled bool
	forkedFromSlug           string
	Problem
	revisions      []Revision
	grants         []Grant
	aclHistory     []ACLRevision
	draftHistory   []storedDraft
	sectionHistory []SectionRevision
	meta           problemMeta
}

type IdentityDirectory interface {
	IsAdmin(id uuid.UUID) bool
	TeamIDsForUser(id uuid.UUID) []uuid.UUID
}

// TestAssetStore persists and validates immutable testcase file references.
type TestAssetStore func(actor uuid.UUID, slug string, asset Asset) (Asset, error)

func (s *Service) SetTestAssetStore(store TestAssetStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.testAssetStore = store
}

type Service struct {
	db                           *sql.DB
	transaction                  *sql.Tx
	draftComponents              map[uuid.UUID]storedDraft
	testAssetStore               TestAssetStore
	tagLookup                    func(string) (Tag, bool, error)
	statementPDFValidator        func(uuid.UUID) error
	statementAttachmentValidator func(actor uuid.UUID, slug string, id uuid.UUID, allowOwned bool) error
	statementAttachmentBinder    func(tx *sql.Tx, actor, problemID uuid.UUID, slug string, ids []uuid.UUID) error
	forkAttachmentBinder         func(tx *sql.Tx, actor, problemID uuid.UUID, slug, sourceSlug string, ids []uuid.UUID) error
	mu                           sync.RWMutex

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
		testdata: map[uuid.UUID]TestDataRevision{}, draftComponents: map[uuid.UUID]storedDraft{}, problemTestData: map[uuid.UUID][]uuid.UUID{},
		tagsByKey:  map[string]Tag{},
		identities: identity,
	}
}

// SetDomainPermissions wires the domain evaluator; the api composition root
// calls it once after constructing the domain service.

func (s *Service) Banks() []Bank {
	if s.db != nil {
		banks, err := s.databaseBanks()
		if err != nil {
			panic(err)
		}
		return banks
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
	var err error
	input, err = normalizeBankCreateInput(input)
	if err != nil {
		return Bank{}, err
	}
	if s.db != nil {
		var dbResult0 Bank
		var dbResult1 error
		databaseError := s.runDatabase("", actor, true, "CreateBank", input.Reason, func(rows *Service) error {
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
	if !s.hasMemoryAdminPermission(actor, "admin.problem_banks.manage") {
		return Bank{}, ErrUnauthorized
	}
	input.Slug = strings.ToLower(strings.TrimSpace(input.Slug))
	if !validSlug(input.Slug) {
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
		ID: uuid.New(), Slug: input.Slug, DisplayName: input.DisplayName,
		Kind: BankKindLocal, Adapter: "builtin", IsEnabled: enabled, Config: cloneMap(input.Config),
		CreatedAt: now, UpdatedAt: now,
	}
	s.banks[bank.ID] = bank
	s.banksBySlug[bank.Slug] = bank.ID

	return bank, nil
}

func normalizeBankCreateInput(input BankInput) (BankInput, error) {
	input.Slug = strings.ToLower(strings.TrimSpace(input.Slug))
	input.DisplayName = strings.TrimSpace(input.DisplayName)
	if !validSlug(input.Slug) || input.DisplayName == "" || utf8.RuneCountInString(input.DisplayName) > 128 {
		return BankInput{}, ErrInvalidInput
	}
	if strings.TrimSpace(input.Reason) == "" {
		if input.Reason != "" {
			return BankInput{}, ErrInvalidInput
		}
	} else if len(input.Reason) > 2048 {
		return BankInput{}, ErrInvalidInput
	} else {
		input.Reason = strings.TrimSpace(input.Reason)
	}
	return input, nil
}

// UpdateBank changes only the mutable display name and enabled state. Identity,
// slug, kind, adapter and bank ownership are immutable.
func (s *Service) UpdateBank(actor, id uuid.UUID, input BankUpdateInput) (Bank, error) {
	var err error
	input, err = normalizeBankUpdateInput(input)
	if err != nil {
		return Bank{}, err
	}
	if s.db != nil {
		return s.updateBankDatabase(actor, id, input)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if actor == uuid.Nil || !s.hasMemoryAdminPermission(actor, "admin.problem_banks.manage") {
		return Bank{}, ErrUnauthorized
	}
	bank, ok := s.banks[id]
	if !ok {
		return Bank{}, ErrNotFound
	}
	changed, err := applyBankUpdate(&bank, input)
	if err != nil {
		return Bank{}, err
	}
	if changed {
		s.banks[id] = bank
	}
	return bank, nil
}

func normalizeBankUpdateInput(input BankUpdateInput) (BankUpdateInput, error) {
	if input.DisplayName == nil && input.IsEnabled == nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		return BankUpdateInput{}, ErrInvalidInput
	}
	if input.DisplayName != nil {
		name := strings.TrimSpace(*input.DisplayName)
		if name == "" || utf8.RuneCountInString(name) > 128 {
			return BankUpdateInput{}, ErrInvalidInput
		}
		input.DisplayName = &name
	}
	input.Reason = strings.TrimSpace(input.Reason)
	return input, nil
}

func applyBankUpdate(bank *Bank, input BankUpdateInput) (bool, error) {
	if bank.Kind == BankKindRemote {
		return false, ErrRemoteBank
	}
	if bank.IsPrimary && input.IsEnabled != nil && !*input.IsEnabled {
		return false, ErrInvalidInput
	}
	originalName, originalEnabled := bank.DisplayName, bank.IsEnabled
	if input.DisplayName != nil {
		bank.DisplayName = *input.DisplayName
	}
	if input.IsEnabled != nil {
		bank.IsEnabled = *input.IsEnabled
	}
	changed := bank.DisplayName != originalName || bank.IsEnabled != originalEnabled
	if changed {
		bank.UpdatedAt = time.Now().UTC()
	}
	return changed, nil
}

func (s *Service) Types() []TypeDefinition {
	if s.db != nil {
		items, err := s.databaseTypes()
		if err != nil {
			panic(err)
		}
		return items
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

// ListFilter selects ACL-visible problems. TeamID filters ACL recipients;
// OwnerID filters the immutable individual author.
type ListFilter struct {
	ProblemIDs []uuid.UUID
	Scope      string
	TeamID     *uuid.UUID
	OwnerID    uuid.UUID
	BankID     uuid.UUID
	// BankIDs is the multi-bank form of BankID (a problem matches when it
	// belongs to ANY of the listed banks); both compose with an OR.
	BankIDs []uuid.UUID
	// Advanced-search filters (all optional, AND-composed): q matches the
	// slug, any locale title, and tag names case-insensitively; difficulty
	// and tags narrow the curation metadata exactly (tags: every requested
	// tag must be present).
	Q          string
	Difficulty Difficulty
	Tags       []string
}

func (s *Service) ListProblems(actor uuid.UUID, filter ...ListFilter) []ProblemSummary {
	return s.listProblems(actor, false, filter...)
}

func (s *Service) listProblems(actor uuid.UUID, catalog bool, filter ...ListFilter) []ProblemSummary {
	if s.db != nil {
		var f ListFilter
		if len(filter) != 0 {
			f = filter[0]
		}
		items, _, err := s.databaseProblemPageWithCatalog(actor, f, 1, 0, catalog)
		if err != nil {
			panic(err)
		}
		return items
	}

	var f ListFilter
	if len(filter) != 0 {
		f = filter[0]
	}
	catalogAllowed := catalog && s.canViewCatalog(actor)
	if f.Scope == "" && catalogAllowed {
		f.Scope = "all"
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
		if !s.matchesScope(actor, p, f) {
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
		if !problemMatchesSearch(p, f) {
			continue
		}
		visible := s.canReadLocked(actor, p) || catalogAllowed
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
	return s.createProblem(actor, input, "")
}

func (s *Service) createProblem(actor uuid.UUID, input ProblemInput, forkSourceSlug string) (ProblemDetail, error) {
	if s.db != nil {
		var exists bool
		if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM problem.problems WHERE slug=$1)`, strings.ToLower(strings.TrimSpace(input.Slug))).Scan(&exists); err != nil {
			return ProblemDetail{}, err
		}
		if exists {
			return ProblemDetail{}, ErrSlugExists
		}
		branches, err := s.normalizeBranches(input.Branches)
		if err != nil {
			return ProblemDetail{}, err
		}
		var attachErr error
		if forkSourceSlug != "" {
			_, attachErr = s.validateForkStatementAttachments(actor, forkSourceSlug, strings.ToLower(strings.TrimSpace(input.Slug)), branches)
		} else {
			_, attachErr = s.validateStatementAttachments(actor, strings.ToLower(strings.TrimSpace(input.Slug)), branches, true)
		}
		if attachErr != nil {
			return ProblemDetail{}, ErrInvalidInput
		}
		input.Branches = branches
		config, err := s.materializeTypeConfigLocked(actor, input.Slug, input.TypeConfig)
		if err != nil {
			return ProblemDetail{}, err
		}
		input.TypeConfig = config

		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(input.Slug, actor, true, "CreateProblem", input.Reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.createProblem(actor, input, forkSourceSlug)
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
	if !validLimits(input.TimeLimitMS, input.MemoryLimitKB) {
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
	var attachmentIDs []uuid.UUID
	if forkSourceSlug != "" {
		attachmentIDs, err = s.validateForkStatementAttachments(actor, forkSourceSlug, input.Slug, locales)
	} else {
		attachmentIDs, err = s.validateStatementAttachments(actor, input.Slug, locales, true)
	}
	if err != nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	now := time.Now().UTC()
	p := &storedProblem{
		forkedFromSlug: forkSourceSlug,
		Problem: Problem{
			ID: uuid.New(), BankID: bank.ID, Slug: input.Slug, OwnerID: actor,
			CreatedAt: now, UpdatedAt: now,
		},
	}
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
		ID: uuid.New(), ProblemID: p.ID, RevisionNo: 1,
		TypeCode: input.TypeCode, TypeConfig: cloneMap(input.TypeConfig),
		TimeLimitMS: input.TimeLimitMS, MemoryLimitKB: input.MemoryLimitKB,
		Branches:  locales,
		CreatedBy: actor, Reason: normalizeRevisionReason(input.Reason), CreatedAt: now, State: StateDraft,
		metadata: metadataOf(p), Action: "create", OperationID: uuid.New(),
	}
	p.revisions = append(p.revisions, revision)
	p.CurrentRevisionID = revision.ID
	for _, section := range []string{"statement", "config", "testdata"} {
		if err := appendSectionRevision(p, section, revision.ID, actor, revision.Reason, now, sectionData(p, section)); err != nil {
			return ProblemDetail{}, err
		}
	}
	if len(input.Grants) > 200 {
		return ProblemDetail{}, ErrInvalidInput
	}
	for _, g := range input.Grants {
		if !validSubject(g.Subject) || g.Subject == SubjectUser && g.SubjectID == uuid.Nil || g.Subject == SubjectTeam && g.SubjectID == uuid.Nil || g.Subject == SubjectSitewide && g.SubjectID != uuid.Nil || !validPermission(g.Permission) || !validEffect(g.Effect) || !validTeamRoles(g.TeamRoles) || g.Subject != SubjectTeam && len(g.TeamRoles) > 0 || g.ExpiresAt != nil && !g.ExpiresAt.After(now) {
			return ProblemDetail{}, ErrInvalidInput
		}
		roles := append([]teamModel.Role{}, g.TeamRoles...)
		slices.Sort(roles)
		p.grants = append(p.grants, Grant{ID: uuid.New(), ProblemID: p.ID, Subject: g.Subject, SubjectID: g.SubjectID, TeamRoles: roles, Permission: g.Permission, Effect: g.Effect, ExpiresAt: g.ExpiresAt, CreatedBy: actor, CreatedAt: now})
	}
	if len(p.grants) > 0 {
		p.appendACL(actor, input.Reason)
	}
	if s.transaction == nil {
		if forkSourceSlug != "" && s.forkAttachmentBinder != nil {
			if err := s.forkAttachmentBinder(nil, actor, p.ID, p.Slug, forkSourceSlug, attachmentIDs); err != nil {
				return ProblemDetail{}, ErrInvalidInput
			}
		} else if s.statementAttachmentBinder != nil {
			if err := s.statementAttachmentBinder(nil, actor, p.ID, p.Slug, attachmentIDs); err != nil {
				return ProblemDetail{}, ErrInvalidInput
			}
		}
	}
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
	return s.readerProblem(actor, slug, false)
}

func (s *Service) readerProblem(actor uuid.UUID, slug string, allowCatalog bool) (ProblemDetail, error) {
	if s.db != nil {
		var result ProblemDetail
		action := "ReaderProblem"
		if allowCatalog {
			action = "CatalogReaderProblem"
		}
		err := s.runDatabase(slug, actor, false, action, "", func(rows *Service) error {
			var innerErr error
			result, innerErr = rows.readerProblem(actor, slug, allowCatalog)
			return innerErr
		})
		return result, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || s.readerRevisionLocked(actor, p) == nil ||
		(!s.canReadLocked(actor, p) && !(allowCatalog && s.canViewCatalog(actor))) {
		return ProblemDetail{}, ErrNotFound
	}
	return s.readerDetailLocked(actor, p), nil
}

// CatalogReaderProblem is the published-only reader path for an actor with
// the site catalog-view entitlement. It never grants access to draft content;
// all other problem operations continue to use the ordinary ACL checks.
func (s *Service) CatalogReaderProblem(actor uuid.UUID, slug string) (ProblemDetail, error) {
	return s.readerProblem(actor, slug, true)
}

func (s *Service) canViewCatalog(actor uuid.UUID) bool {
	viewer, ok := s.identities.(interface {
		CanViewCatalog(uuid.UUID, teamModel.Permission) bool
	})
	return ok && viewer.CanViewCatalog(actor, teamModel.PermProblemViewAll)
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
	if !s.canLocked(actor, p, PermissionManage) {
		detail.Grants = []Grant{}
	}
	if s.identities == nil || !s.identities.IsAdmin(actor) {
		detail.AccessSummary = nil
	}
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
		return s.databaseRevisionHistory(actor, slug)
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
	now := time.Now().UTC()
	next := Revision{
		ID: uuid.New(), ProblemID: p.ID, RevisionNo: p.nextRevisionNo(),
		TypeCode: current.TypeCode, TypeConfig: cloneMap(current.TypeConfig),
		TimeLimitMS: current.TimeLimitMS, MemoryLimitKB: current.MemoryLimitKB,
		Branches: cloneBranches(current.Branches), TestdataID: current.TestdataID, FileManifestID: current.FileManifestID, CreatedBy: actor,
		Reason: normalizeRevisionReason(update.Reason), CreatedAt: now, State: StateDraft,
		metadata: metadataOf(p),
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
	if !s.validTypeLocked(next.TypeCode, next.TypeConfig) ||
		!validLimits(next.TimeLimitMS, next.MemoryLimitKB) ||
		!validRevisionReason(update.Reason) {
		return ProblemDetail{}, ErrInvalidInput
	}
	locales, err := s.normalizeBranches(next.Branches)
	if err != nil {
		return ProblemDetail{}, err
	}
	if _, err := s.validateStatementAttachments(actor, p.Slug, locales, false); err != nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	next.Branches = locales
	return s.commitRevisionLocked(actor, p, next)
}

func (s *Service) DeleteProblem(actor uuid.UUID, slug, reason string) error {
	_, err := s.DeleteProblemWithResult(actor, slug, reason)
	return err
}

func (s *Service) deleteProblemLocked(actor uuid.UUID, p *storedProblem, reason string) error {
	now := time.Now().UTC()
	current, ok := p.currentRevision()
	if !ok {
		return ErrInvalidCurrentRevision
	}
	current.ID = uuid.New()
	current.RevisionNo = p.nextRevisionNo()
	current.CreatedBy = actor
	current.Reason = normalizeRevisionReason(reason)
	current.CreatedAt = now
	current.PublishedAt = nil
	current.State = StateRetracted
	current.Action = "delete"
	current.OperationID = uuid.New()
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
	return s.restoreProblem(context.Background(), actor, slug, reason, false)
}

func (s *Service) restoreProblem(ctx context.Context, actor uuid.UUID, slug, reason string, trashMode bool) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		action := "RestoreProblem"
		if trashMode {
			action = "RestoreProblemFromTrash"
		}
		databaseError := s.runDatabase(slug, actor, true, action, reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.restoreProblem(ctx, actor, slug, reason, trashMode)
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
	if trashMode {
		allowed, err := s.canManageTrash(ctx, actor)
		if err != nil {
			return ProblemDetail{}, err
		}
		if !allowed {
			return ProblemDetail{}, ErrUnauthorized
		}
	} else if s.identities == nil || !s.identities.IsAdmin(actor) {
		return ProblemDetail{}, ErrUnauthorized
	}
	p := s.problemBySlugLocked(slug)
	if p == nil {
		return ProblemDetail{}, ErrNotFound
	}
	if p.DeletedAt == nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	source, ok := p.currentRevision()
	if !ok {
		return ProblemDetail{}, ErrInvalidInput
	}
	source.metadata = cloneMetadata(p.metadataFor(source))
	now := time.Now().UTC()
	source.ID = uuid.New()
	source.RevisionNo = p.nextRevisionNo()
	source.CreatedBy = actor
	source.Reason = normalizeRevisionReason(reason)
	source.CreatedAt = now
	source.State = StateDraft
	source.PublishedAt = nil
	source.Action = "restore_problem"
	source.OperationID = uuid.New()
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
		return s.databasePermission(actor, slug, permission)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	return p != nil && s.canLocked(actor, p, permission)
}

// CanID evaluates current permission against an immutable problem identity,
// avoiding authorization through a slug that may have been recycled.
func (s *Service) CanID(actor, problemID uuid.UUID, permission Permission) bool {
	if s.db != nil {
		return s.CanIDOn(s.db, actor, problemID, permission)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problems[problemID]
	return p != nil && s.canLocked(actor, p, permission)
}

// CanIDOn evaluates problem permission in the supplied database snapshot.
func (s *Service) CanIDOn(query problemQueryRower, actor, problemID uuid.UUID, permission Permission) bool {
	prefix, args := s.directoryRights(actor, directoryCandidates(ListFilter{ProblemIDs: []uuid.UUID{problemID}}, ""))
	field := "can_view"
	if permission == PermissionEdit {
		field = "can_edit"
	} else if permission == PermissionManage {
		field = "owner"
	}
	var allowed bool
	err := query.QueryRow(prefix+` SELECT `+field+` FROM rights`, args...).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		panic(err)
	}
	return allowed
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
	summary.AccessSummary = s.accessSummaryLocked(p)
	summary.Tags, summary.Difficulty = s.viewMetaLocked(p)
	summary.MetaUpdatedBy, summary.MetaUpdatedAt = p.meta.UpdatedBy, p.meta.UpdatedAt
	if len(summary.Languages) > 0 {
		summary.Languages = append([]ProblemLanguage(nil), summary.Languages...)
	}
	if !includeTemplates {
		for i := range summary.Languages {
			summary.Languages[i].Template = ""
		}
		for i, branch := range summary.CurrentRevision.Branches {
			summary.CurrentRevision.Branches[i] = LocalizedContent{Branch: branch.Branch, Language: branch.Language, Title: branch.Title}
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
	if revision.ID == uuid.Nil || revision.ProblemID != p.ID || revision.RevisionNo != p.nextRevisionNo() {
		return ProblemDetail{}, ErrInvalidCurrentRevision
	}
	if revision.metadata == nil {
		revision.metadata = metadataOf(p)
	}
	var previous Revision
	if current, ok := p.currentRevision(); ok {
		previous = current
	}
	p.revisions = append(p.revisions, revision)
	p.CurrentRevisionID = revision.ID
	if revision.State == StateActive && revision.PublishedAt != nil {
		p.PublishedRevisionID = revision.ID
	}
	p.UpdatedAt = revision.CreatedAt
	if metadata := revision.metadata; metadata != nil {
		p.meta = cloneMetadata(metadata).Meta
		p.Languages = append([]ProblemLanguage(nil), metadata.Languages...)
	}
	if previous.ID != uuid.Nil {
		now := revision.CreatedAt
		if !reflect.DeepEqual(previous.Branches, revision.Branches) {
			if err := appendSectionRevision(p, "statement", revision.ID, actor, revision.Reason, now, sectionData(p, "statement")); err != nil {
				return ProblemDetail{}, err
			}
		}
		if previous.TypeCode != revision.TypeCode || !reflect.DeepEqual(previous.TypeConfig, revision.TypeConfig) || previous.TimeLimitMS != revision.TimeLimitMS || previous.MemoryLimitKB != revision.MemoryLimitKB || !reflect.DeepEqual(previous.metadata, revision.metadata) {
			if err := appendSectionRevision(p, "config", revision.ID, actor, revision.Reason, now, sectionData(p, "config")); err != nil {
				return ProblemDetail{}, err
			}
		}
		if previous.TestdataID != revision.TestdataID || previous.FileManifestID != revision.FileManifestID {
			if err := appendSectionRevision(p, "testdata", revision.ID, actor, revision.Reason, now, sectionData(p, "testdata")); err != nil {
				return ProblemDetail{}, err
			}
		}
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

// ApplyTranslatedBranch appends a translation draft using the same editor authority.
func (s *Service) ApplyTranslatedBranch(actor uuid.UUID, slug string, content LocalizedContent, reason string) (ProblemDetail, error) {
	return s.ApplyTranslatedBranchForProblem(actor, uuid.Nil, slug, content, reason)
}

// ApplyTranslatedBranchForProblem binds a queued translation to the immutable
// problem identity. In database mode the existing write transaction locks the
// current problem row and checks the identity before appending the revision.
func (s *Service) ApplyTranslatedBranchForProblem(actor, expectedProblemID uuid.UUID, slug string, content LocalizedContent, reason string) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "ApplyTranslatedBranch", reason, func(rows *Service) error {
			p := rows.problemBySlugLocked(strings.ToLower(strings.TrimSpace(slug)))
			if p == nil || (expectedProblemID != uuid.Nil && p.ID != expectedProblemID) {
				dbResult1 = ErrNotFound
				return dbResult1
			}
			dbResult0, dbResult1 = rows.ApplyTranslatedBranchForProblem(actor, expectedProblemID, slug, content, reason)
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
	if p == nil || p.DeletedAt != nil || (expectedProblemID != uuid.Nil && p.ID != expectedProblemID) || !s.canLocked(actor, p, PermissionEdit) {
		return ProblemDetail{}, ErrNotFound
	}
	current, ok := p.currentRevision()
	if !ok {
		return ProblemDetail{}, ErrInvalidCurrentRevision
	}
	if err := s.validateStatement(content); err != nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	if _, err := s.validateStatementAttachments(actor, slug, []LocalizedContent{content}, false); err != nil {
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

func (s *Service) canReadLocked(actor uuid.UUID, p *storedProblem) bool {
	return s.readerRevisionLocked(actor, p) != nil && s.canLocked(actor, p, PermissionView)
}

func (s *Service) canLocked(actor uuid.UUID, p *storedProblem, permission Permission) bool {
	if actor == uuid.Nil {
		return false
	}
	if identities, ok := s.identities.(interface{ IsActiveUser(uuid.UUID) bool }); ok && !identities.IsActiveUser(actor) {
		return false
	}
	if actor == p.OwnerID || s.identities != nil && s.identities.IsAdmin(actor) {
		return true
	}
	if permission == PermissionManage || s.explicitDenialLocked(actor, p, permission) {
		return false
	}
	roles, now := s.membershipRoles(actor), time.Now()
	for _, g := range p.grants {
		if g.Effect == EffectAllow && covers(g.Permission, permission) && grantApplies(g, actor, roles, now) {
			return true
		}
	}
	return false
}

// CanDownloadSubmissionTestdata allows editors and management entitlements as
// usual; viewers may download only when the current problem ACL enables it.
func (s *Service) CanDownloadSubmissionTestdata(actor uuid.UUID, slug string) bool {
	if s.db != nil {
		return s.databaseTestdataDownloadPermission(actor, slug)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	return p != nil && p.DeletedAt == nil && (s.canLocked(actor, p, PermissionEdit) || p.testdataDownloadsEnabled && s.canLocked(actor, p, PermissionView))
}

// CanDownloadSubmissionTestdataTx evaluates the same current ACL policy using
// an existing SQL snapshot, without acquiring another connection from s.db.
func (s *Service) CanDownloadSubmissionTestdataTx(tx *sql.Tx, actor uuid.UUID, slug string) bool {
	if tx == nil {
		return s.CanDownloadSubmissionTestdata(actor, slug)
	}
	if s.db != nil {
		return s.databaseTestdataDownloadPermissionOn(tx, actor, slug)
	}
	return s.CanDownloadSubmissionTestdata(actor, slug)
}

// CanDownloadSubmissionTestdataIDTx evaluates the submission testcase policy
// against the problem identity pinned to the submission.
func (s *Service) CanDownloadSubmissionTestdataIDTx(tx *sql.Tx, actor, problemID uuid.UUID) bool {
	if problemID == uuid.Nil {
		return false
	}
	if s.db != nil {
		if tx != nil {
			return s.databaseTestdataDownloadPermissionByIDOn(tx, actor, problemID)
		}
		return s.databaseTestdataDownloadPermissionByIDOn(s.db, actor, problemID)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problems[problemID]
	return p != nil && p.DeletedAt == nil && (s.canLocked(actor, p, PermissionEdit) || p.testdataDownloadsEnabled && s.canLocked(actor, p, PermissionView))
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
	return subject == SubjectUser || subject == SubjectTeam || subject == SubjectSitewide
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

func (p *storedProblem) nextRevisionNo() int {
	n := 0
	for _, r := range p.revisions {
		if r.RevisionNo > n {
			n = r.RevisionNo
		}
	}
	return n + 1
}
