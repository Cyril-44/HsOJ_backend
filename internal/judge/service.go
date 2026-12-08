package judge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

var (
	ErrSubmissionNotFound       = errors.New("submission not found")
	ErrSubmissionForbidden      = errors.New("submission permission denied")
	ErrInvalidSubmission        = errors.New("invalid submission")
	ErrJudgeUnavailable         = errors.New("judge is unavailable")
	ErrInvalidArtifactReference = errors.New("invalid judge artifact reference")
	// 细分提交校验失败原因：API 各自映射错误码，前端按码给出准确提示。
	ErrUnsupportedLanguage       = errors.New("language not supported by this problem")
	ErrProblemNotReady           = errors.New("problem revision is not published")
	ErrJudgeConfigInvalid        = errors.New("problem judge configuration is invalid")
	ErrPartnerSourceMismatch     = errors.New("partner source mismatch for communication mode")
	ErrTestdataUnpublished       = errors.New("problem has no published test data")
	ErrContestSubmissionRequired = errors.New("use the contest submission endpoint for this problem")
)

type ProblemStore interface {
	Problem(actor uuid.UUID, slug string) (problem.ProblemDetail, error)
	PublishedInputs(actor uuid.UUID, slug string) (problem.ProblemDetail, problem.TestDataRevision, error)
	Can(actor uuid.UUID, slug string, permission problem.Permission) bool
	CanID(actor, problemID uuid.UUID, permission problem.Permission) bool
	CanDownloadSubmissionTestdataIDTx(tx *sql.Tx, actor, problemID uuid.UUID) bool
}

type IdentityStore interface {
	IsAdmin(id uuid.UUID) bool
	IsTeamMember(teamID, userID uuid.UUID) bool
}

type SubmissionStatus string

const (
	SubmissionStatusQueued  SubmissionStatus = "queued"
	SubmissionStatusRunning SubmissionStatus = "running"
	SubmissionStatusDone    SubmissionStatus = "done"
	SubmissionStatusFailed  SubmissionStatus = "failed"
)

type SubmissionInput struct {
	Temporary   *TemporaryInput
	Actor       uuid.UUID
	TeamID      uuid.UUID
	ProblemSlug string
	Language    string
	SourceText  string
	Answers     []AnswerInput
	// PartnerSourceText carries the second program of dual-source
	// communication submissions; required there, forbidden elsewhere.
	PartnerSourceText      string
	DefaultOpen            bool
	OpenSource             *bool
	Public                 *bool
	Reason                 string
	IdempotencyKey         string
	ContestID              uuid.UUID
	VirtualParticipationID uuid.UUID
}

type SubmissionRevision struct {
	ResultVisibility      string           `json:"resultVisibility,omitempty"`
	CompilationFinishedAt *time.Time       `json:"compilationFinishedAt,omitempty"`
	CompilationStatus     string           `json:"compilationStatus,omitempty"`
	ID                    uuid.UUID        `json:"id"`
	RevisionNo            int              `json:"revisionNo"`
	Trigger               string           `json:"trigger"`
	JobID                 uuid.UUID        `json:"jobId"`
	RunID                 string           `json:"runId"`
	ProblemRevisionID     uuid.UUID        `json:"problemRevisionId"`
	TestdataRevisionID    uuid.UUID        `json:"testdataRevisionId"`
	SourceSHA256          string           `json:"sourceSha256"`
	IsOpenSource          bool             `json:"isOpenSource"`
	RequestedBy           uuid.UUID        `json:"requestedBy"`
	Reason                string           `json:"reason,omitempty"`
	Status                SubmissionStatus `json:"status"`
	Verdict               string           `json:"verdict"`
	VerdictCode           string           `json:"verdictCode,omitempty"`
	Score                 float64          `json:"score"`
	MaxScore              *float64         `json:"maxScore,omitempty"`
	SubtaskResults        []SubtaskResult  `json:"subtaskResults,omitempty"`
	Message               string           `json:"message,omitempty"`
	CompileOutput         *Artifact        `json:"compileOutput,omitempty"`
	TotalTimeMS           int64            `json:"totalTimeMs"`
	// Derived on read, so historical rows do not need to be rewritten.
	MaxTimeMS       int64               `json:"maxTimeMs,omitempty"`
	PeakMemoryKB    int64               `json:"peakMemoryKb"`
	CaseResults     []CaseRecord        `json:"cases"`
	ExpectedCaseIDs []string            `json:"-"`
	Progress        *SubmissionProgress `json:"progress,omitempty"`
	scoreMeta       *scoreSnapshot      `json:"-"`
	partialCases    map[string]bool
	CreatedAt       time.Time  `json:"createdAt"`
	FinishedAt      *time.Time `json:"finishedAt,omitempty"`
}

type CaseRecord struct {
	CaseID         string     `json:"caseId"`
	CaseNo         int        `json:"caseNo"`
	Status         string     `json:"status"`
	Verdict        string     `json:"verdict"`
	VerdictCode    string     `json:"verdictCode,omitempty"`
	Score          float64    `json:"score"`
	MaxScore       *float64   `json:"maxScore,omitempty"`
	GroupName      string     `json:"groupName,omitempty"`
	GroupOrdinal   int        `json:"groupOrdinal,omitempty"`
	StageATimeMS   *int64     `json:"stageATimeMs,omitempty"`
	StageBTimeMS   *int64     `json:"stageBTimeMs,omitempty"`
	TimeMS         int64      `json:"timeMs"`
	WallTimeMS     int64      `json:"wallTimeMs"`
	MemoryKB       int64      `json:"memoryKb"`
	ExitCode       int        `json:"exitCode"`
	Message        string     `json:"message,omitempty"`
	CheckerMessage string     `json:"checkerMessage,omitempty"`
	Sandbox        string     `json:"sandbox,omitempty"`
	Artifacts      *Artifacts `json:"artifacts,omitempty"`
}

type Submission struct {
	Sharing                SubmissionSharing `json:"sharing"`
	Temporary              bool              `json:"temporary,omitempty"`
	ID                     uuid.UUID         `json:"id"`
	UserID                 uuid.UUID         `json:"userId"`
	TeamID                 uuid.UUID         `json:"teamId,omitzero"`
	ContestID              uuid.UUID         `json:"contestId,omitempty"`
	BatchID                uuid.UUID         `json:"batchId,omitzero"`
	BatchContestant        string            `json:"batchContestant,omitempty"`
	VirtualParticipationID uuid.UUID         `json:"virtualParticipationId,omitempty"`
	ProblemID              uuid.UUID         `json:"problemId"`
	ProblemSlug            string            `json:"problemSlug"`
	ProblemTitle           string            `json:"problemTitle,omitempty"`
	Language               string            `json:"language"`
	CodeBytes              int64             `json:"codeBytes"`
	CurrentRevisionID      uuid.UUID         `json:"currentRevisionId"`
	CreatedAt              time.Time         `json:"createdAt"`
	UpdatedAt              time.Time         `json:"updatedAt"`
}

type SubmissionView struct {
	CanEditSharing bool              `json:"canEditSharing"`
	Answers        []SubmittedAnswer `json:"answers,omitempty"`
	Submission
	Source             *string              `json:"source,omitempty"`
	SourceAvailable    bool                 `json:"sourceAvailable"`
	CodePermission     string               `json:"codePermission"`
	CurrentRevision    SubmissionRevision   `json:"currentRevision"`
	Revisions          []SubmissionRevision `json:"revisions"`
	ResultVisibility   string               `json:"resultVisibility"`
	CaseFilesAvailable bool                 `json:"caseFilesAvailable"`
	CanRejudge         bool                 `json:"canRejudge"`
}

type StoredSubmission struct {
	sharingHistory []SubmissionSharing
	temporary      *TemporarySnapshot
	Submission
	batchContestID uuid.UUID
	batchOwnerID   uuid.UUID
	source         string
	partnerSource  string
	answers        []SubmittedAnswer
	revisions      []SubmissionRevision
	jobs           map[uuid.UUID]uuid.UUID
}

type LiveEvent struct {
	Type string         `json:"type"`
	Data SubmissionView `json:"data"`
}

type subscriber struct {
	id  int64
	out chan LiveEvent
}

type idempotencyRecord struct {
	Fingerprint string
	Response    SubmissionView
}

type Service struct {
	db          *sql.DB
	tx          *sql.Tx
	pendingJobs []queuedJob
	mu          sync.RWMutex

	problems          ProblemStore
	identities        IdentityStore
	items             map[uuid.UUID]*StoredSubmission
	byJob             map[uuid.UUID]uuid.UUID
	artifacts         map[uuid.UUID]storedArtifact
	objects           ObjectStore
	artifactStore     ArtifactStore
	storageInfo       *StorageEndpoint
	contestVisibility ContestVisibilitySource
	teamAccess        TeamAccessSource

	subscribers   map[uuid.UUID]map[int64]subscriber
	sampleResults map[uuid.UUID]JobResult
	sampleJobs    map[uuid.UUID]queuedJob
	idempotency   map[string]idempotencyRecord
	nextSubID     int64
}

func NewService(problems ProblemStore, identities IdentityStore) *Service {
	return &Service{
		problems: problems, identities: identities,
		items: map[uuid.UUID]*StoredSubmission{}, byJob: map[uuid.UUID]uuid.UUID{},
		artifacts:   map[uuid.UUID]storedArtifact{},
		subscribers: map[uuid.UUID]map[int64]subscriber{},
		idempotency: map[string]idempotencyRecord{},
		sampleJobs:  map[uuid.UUID]queuedJob{},
	}
}

type JobPublisher func(context.Context, Job) error

func (s *Service) Create(ctx context.Context, input SubmissionInput, publish JobPublisher) (SubmissionView, error) {
	if s.db != nil {
		input.IdempotencyKey = scopedIdempotencyKey(input.Actor, input.IdempotencyKey)
		var view SubmissionView
		err := s.runDatabase("__new__", input.Actor, true, "Create", input.Reason, func(rows *Service) error {
			var err error
			view, err = rows.Create(ctx, input, rows.captureJob)
			return err
		})
		if err == nil {
			s.publish(view.ID, LiveEvent{Type: "submission.created", Data: view})
		}
		return view, err
	}

	input.ProblemSlug = strings.ToLower(strings.TrimSpace(input.ProblemSlug))
	input.Language = strings.ToLower(strings.TrimSpace(input.Language))
	if input.Actor == uuid.Nil || input.ProblemSlug == "" && input.Temporary == nil || len(input.SourceText) > 1024*1024 || !validRevisionReason(input.Reason) {
		return SubmissionView{}, ErrInvalidSubmission
	}
	if s.problems == nil || s.identities == nil {
		return SubmissionView{}, ErrJudgeUnavailable
	}
	if input.VirtualParticipationID != uuid.Nil && input.ContestID == uuid.Nil {
		return SubmissionView{}, ErrInvalidSubmission
	}
	if input.ContestID != uuid.Nil && (input.TeamID != uuid.Nil || input.OpenSource != nil && *input.OpenSource || input.Public != nil && *input.Public) {
		return SubmissionView{}, ErrInvalidSubmission
	}
	if input.TeamID != uuid.Nil && !s.identities.IsTeamMember(input.TeamID, input.Actor) {
		return SubmissionView{}, ErrSubmissionForbidden
	}
	if input.ContestID == uuid.Nil && input.Temporary == nil {
		if gate, ok := s.contestVisibility.(interface {
			HasActiveContestProblem(uuid.UUID, string, time.Time) bool
		}); ok && gate.HasActiveContestProblem(input.Actor, input.ProblemSlug, time.Now().UTC()) {
			return SubmissionView{}, ErrContestSubmissionRequired
		}
	}
	var detail problem.ProblemDetail
	var contestTests problem.TestDataRevision
	var temporary *TemporarySnapshot
	var err error
	if input.Temporary != nil {
		if input.TeamID != uuid.Nil || input.ContestID != uuid.Nil || input.ProblemSlug != "" || input.SourceText != "" || input.PartnerSourceText != "" || len(input.Answers) > 0 || input.OpenSource != nil && *input.OpenSource || input.Public != nil && *input.Public {
			return SubmissionView{}, ErrInvalidSubmission
		}
		copyInput := *input.Temporary
		input.Temporary = &copyInput
		detail, contestTests, temporary, input.SourceText, err = s.temporaryInputs(ctx, input.Actor, input.Temporary, input.Language)
		if err != nil {
			return SubmissionView{}, err
		}
	} else if input.VirtualParticipationID != uuid.Nil {
		store, ok := s.problems.(VirtualContestInputStore)
		if !ok {
			return SubmissionView{}, ErrSubmissionForbidden
		}
		detail, contestTests, err = store.VirtualContestInputs(input.Actor, input.ContestID, input.VirtualParticipationID, input.ProblemSlug)
		if err != nil {
			return SubmissionView{}, err
		}
	} else if input.ContestID != uuid.Nil {
		store, ok := s.problems.(ContestInputStore)
		if !ok {
			return SubmissionView{}, ErrSubmissionForbidden
		}
		detail, contestTests, err = store.ContestInputs(input.Actor, input.ContestID, input.ProblemSlug)
		if err != nil {
			return SubmissionView{}, err
		}
	} else {
		detail, contestTests, err = s.problems.PublishedInputs(input.Actor, input.ProblemSlug)
	}
	if err != nil {
		return SubmissionView{}, ErrSubmissionForbidden
	}
	detail, ready := problem.PublishedDetail(detail)
	if !ready {
		return SubmissionView{}, ErrProblemNotReady
	}
	outputOnly := detail.CurrentRevision.TypeCode == "output_only"
	if outputOnly {
		if input.Language != "" || input.SourceText != "" || input.PartnerSourceText != "" {
			return SubmissionView{}, ErrInvalidSubmission
		}
		input.Language = "output_only"
	} else {
		if !validSubmissionLanguage(input.Language) || len(input.SourceText) == 0 || len(input.Answers) > 0 {
			return SubmissionView{}, ErrInvalidSubmission
		}
		if _, allowed := problem.FindProblemLanguage(detail.Languages, input.Language); !allowed {
			return SubmissionView{}, ErrUnsupportedLanguage
		}
	}
	judgeConfig, err := problem.ParseJudgeConfig(detail.CurrentRevision.TypeConfig)
	if err != nil || problem.ValidateJudgeConfig(detail.CurrentRevision.TypeCode, judgeConfig) != nil {
		return SubmissionView{}, ErrJudgeConfigInvalid
	}
	dualCommunication := judgeConfig.Communication != nil && judgeConfig.Communication.Mode == "dual_source"
	if dualCommunication != (strings.TrimSpace(input.PartnerSourceText) != "") {
		return SubmissionView{}, ErrPartnerSourceMismatch
	}
	if len(input.PartnerSourceText) > 1024*1024 {
		return SubmissionView{}, ErrInvalidSubmission
	}
	testdata := contestTests
	if err != nil || testdata.PublishedAt == nil || countCases(testdata) == 0 {
		return SubmissionView{}, ErrTestdataUnpublished
	}
	if outputOnly {
		if err := validateAnswers(input.Answers, testdata); err != nil {
			return SubmissionView{}, err
		}
	}
	isOpen := input.DefaultOpen
	if temporary != nil {
		isOpen = false
	}
	if input.OpenSource != nil {
		isOpen = *input.OpenSource
	}
	if input.ContestID != uuid.Nil {
		isOpen = false
	}
	isPublic := input.Public != nil && *input.Public
	isOpen = isOpen && isPublic
	idempotencyKey := strings.TrimSpace(input.IdempotencyKey)
	if len(idempotencyKey) > 255 {
		return SubmissionView{}, ErrInvalidSubmission
	}
	fingerprint := submissionFingerprint(input, isOpen)
	releaseIdempotency := false
	if idempotencyKey != "" {
		s.mu.Lock()
		if existing, exists := s.idempotency[idempotencyKey]; exists {
			s.mu.Unlock()
			if existing.Fingerprint != fingerprint || existing.Response.ID == uuid.Nil {
				return SubmissionView{}, ErrInvalidSubmission
			}
			return existing.Response, nil
		}
		s.idempotency[idempotencyKey] = idempotencyRecord{Fingerprint: fingerprint}
		s.mu.Unlock()
		releaseIdempotency = true
		defer func() {
			if releaseIdempotency {
				s.mu.Lock()
				delete(s.idempotency, idempotencyKey)
				s.mu.Unlock()
			}
		}()
	}

	now := time.Now().UTC()
	stored, job, err := s.prepareSubmission(ctx, input, detail, testdata, temporary, uuid.Nil, isOpen, isPublic, now)
	if err != nil {
		return SubmissionView{}, err
	}
	id := stored.ID
	jobID, err := uuid.Parse(job.JobID)
	if err != nil {
		return SubmissionView{}, ErrInvalidSubmission
	}
	if publish != nil {
		if err := publish(ctx, job); err != nil {
			return SubmissionView{}, ErrJudgeUnavailable
		}
	}

	s.mu.Lock()
	view, err := s.viewLocked(input.Actor, stored)
	if err != nil {
		s.mu.Unlock()
		return SubmissionView{}, err
	}
	s.items[id] = stored
	s.byJob[jobID] = id

	s.nextSubID++
	if idempotencyKey != "" {
		s.idempotency[idempotencyKey] = idempotencyRecord{Fingerprint: fingerprint, Response: view}
	}
	s.mu.Unlock()
	releaseIdempotency = false
	s.publish(id, LiveEvent{Type: "submission.created", Data: view})
	return view, nil
}

// prepareSubmission builds the immutable initial record and materializes its worker job.
// Admission, access checks, and idempotency remain the caller's responsibility.
func (s *Service) prepareSubmission(ctx context.Context, input SubmissionInput, detail problem.ProblemDetail, testdata problem.TestDataRevision, temporary *TemporarySnapshot, batchID uuid.UUID, isOpen, isPublic bool, now time.Time) (*StoredSubmission, Job, error) {
	objects, storage, err := s.objectPipeline()
	if err != nil {
		return nil, Job{}, err
	}
	sharing := SubmissionSharing{ID: uuid.New(), Version: 1, IsPublic: isPublic, IsOpenSource: isOpen, ChangedBy: input.Actor, CreatedAt: now, Reason: strings.TrimSpace(input.Reason)}
	id, jobID := uuid.New(), uuid.New()
	sourceSum := sha256.Sum256([]byte(input.SourceText))
	revision := SubmissionRevision{ID: uuid.New(), RevisionNo: 1, Trigger: "submit", JobID: jobID, ProblemRevisionID: detail.CurrentRevision.ID, TestdataRevisionID: testdata.ID, SourceSHA256: hex.EncodeToString(sourceSum[:]), IsOpenSource: isOpen, RequestedBy: input.Actor, Reason: strings.TrimSpace(input.Reason), Status: SubmissionStatusQueued, Verdict: "queued", CreatedAt: now}
	stored := &StoredSubmission{Submission: Submission{Sharing: sharing, Temporary: temporary != nil, ID: id, UserID: input.Actor, TeamID: input.TeamID, ContestID: input.ContestID, BatchID: batchID, VirtualParticipationID: input.VirtualParticipationID, ProblemID: detail.ID, ProblemSlug: detail.Slug, ProblemTitle: problemTitle(detail), Language: input.Language, CurrentRevisionID: revision.ID, CreatedAt: now, UpdatedAt: now}, sharingHistory: []SubmissionSharing{sharing}, temporary: temporary, source: input.SourceText, partnerSource: input.PartnerSourceText, revisions: []SubmissionRevision{revision}, jobs: map[uuid.UUID]uuid.UUID{jobID: id}}
	if detail.CurrentRevision.TypeCode == "output_only" {
		if err := storeAnswers(ctx, objects, stored, input.Answers); err != nil {
			return nil, Job{}, err
		}
		revision.SourceSHA256 = answerDigest(input.Answers)
	}
	stored.Submission.CodeBytes = submissionCodeBytes(input.SourceText, input.PartnerSourceText, stored.answers)
	_, languageOptions := resolveLanguageOptions(detail.Languages, stored.Language)
	job, err := buildJob(ctx, objects, storage, stored, detail.CurrentRevision, testdata, revision, input.SourceText, input.PartnerSourceText, languageOptions)
	if err != nil {
		return nil, Job{}, err
	}
	revision.RunID, revision.ExpectedCaseIDs = job.RunID, testCaseIDs(job.Tests)
	revision.scoreMeta, revision.VerdictCode = problemScoreSnapshot(detail.CurrentRevision, testdata), VerdictCode(revision.Verdict)
	stored.revisions = []SubmissionRevision{revision}
	return stored, job, nil
}

func (s *Service) List(actor uuid.UUID) []SubmissionView {
	items, _, _ := s.ListPage(actor, SubmissionQuery{})
	return items
}

// SubmissionQuery filters the submission listing.  Scope "mine"/"" keeps the
// historical behaviour (everything visible to the caller); "public" is the
// plaza: submissions on problems with a sitewide ACL viewing grant plus contest
// submissions whose contest is globally visible with a live scoreboard and
// public own scores.
type SubmissionQuery struct {
	Sort                   []SubmissionSort
	Subject                string // all | personal | team (only with scope=team)
	Scope                  string // "" | mine | public
	ProblemSlug            string
	ContestID              uuid.UUID
	VirtualParticipationID uuid.UUID
	TeamID                 uuid.UUID
	Limit                  int
	Cursor                 string
	// Q is a substring search over the problem slug and the submission id
	// (case-insensitive); UserIDs narrows to submissions authored by any of
	// the listed users (the API layer resolves name searches into IDs).
	Q           string
	UserIDs     []uuid.UUID
	Statuses    []string // canonical verdict codes plus queued, running, submitted
	Languages   []string // canonical language IDs (for example cpp, python)
	CreatedFrom *time.Time
	// RestrictedAdmin excludes active or unknown contest rows and strips
	// privileged source, artifact, and rejudge projections for delegated lists.
	RestrictedAdmin bool
	CreatedBefore   *time.Time
	// Offset pagination (1-based): when PageSize > 0 the caller gets a
	// random-access page plus the match total instead of a cursor run.
	Page     int
	PageSize int
}

// ContestVisibilitySource tells the judge service which contests feed the
// public plaza; *domain.Service implements it.
type ContestVisibilitySource interface {
	ContestPubliclyVisible(contestID uuid.UUID) bool
}

type contestBatchAccessPolicy interface {
	CanReadContestBatch(actor, contestID, batchOwnerID uuid.UUID, now time.Time) bool
}

// TeamAccessSource authorizes scope=team listings (team members, team
// admins and above, platform admins); *domain.Service implements it.
type TeamAccessSource interface {
	MayViewTeamSubmissions(teamID, actor uuid.UUID) bool
}

func (s *Service) SetContestVisibilitySource(source ContestVisibilitySource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.contestVisibility = source
}

func (s *Service) SetTeamAccessSource(source TeamAccessSource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.teamAccess = source
}

// ListPage returns one cursor page of visible submissions plus the next
// cursor ("" when exhausted).  Without a Limit the full list is returned
// and the cursor stays empty (compatibility with the unfiltered contract).
// scope=team additionally requires teamId and team-view authorization.
func (s *Service) ListPage(actor uuid.UUID, query SubmissionQuery) ([]SubmissionView, string, error) {
	offset := 0
	if query.Cursor != "" {
		decoded, err := base64.URLEncoding.DecodeString(query.Cursor)
		if err != nil {
			return nil, "", ErrInvalidSubmission
		}
		offset, err = strconv.Atoi(strings.TrimPrefix(string(decoded), "o:"))
		if err != nil || offset < 0 {
			return nil, "", ErrInvalidSubmission
		}
	}
	query.Page, query.PageSize = 1, int(^uint(0)>>1)
	items, _, err := s.ListPaged(actor, query)
	if err != nil {
		return nil, "", err
	}
	offset = min(offset, len(items))
	end := len(items)
	if query.Limit > 0 {
		end = offset + min(query.Limit, len(items)-offset)
	}
	next := ""
	if end < len(items) {
		next = base64.URLEncoding.EncodeToString([]byte(fmt.Sprintf("o:%d", end)))
	}
	return items[offset:end], next, nil
}

// ListPaged returns one random-access page (1-based) of visible
// submissions plus the total match count, newest first.
func (s *Service) ListPaged(actor uuid.UUID, query SubmissionQuery) ([]SubmissionView, int, error) {
	if query.Scope == "all" && (s.identities == nil || !s.identities.IsAdmin(actor)) {
		return nil, 0, ErrSubmissionForbidden
	}
	if query.Scope == "all" && strings.TrimSpace(query.ProblemSlug) == "" {
		return nil, 0, ErrInvalidSubmission
	}
	if s.db != nil {
		return s.listDatabase(actor, query)
	}

	if len(query.Sort) > 0 && strings.TrimSpace(query.ProblemSlug) == "" {
		return nil, 0, ErrInvalidSubmission
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if query.Scope == "team" {
		if query.TeamID == uuid.Nil {
			return nil, 0, ErrInvalidSubmission
		}
		if s.teamAccess == nil || !s.teamAccess.MayViewTeamSubmissions(query.TeamID, actor) {
			return nil, 0, ErrSubmissionForbidden
		}
	}
	items := make([]StoredSubmission, 0, len(s.items))
	for _, item := range s.items {
		items = append(items, *item)
	}

	out := make([]SubmissionView, 0)
	for i := range items {
		if !s.matchesQueryLocked(actor, &items[i], query) {
			continue
		}
		if view, err := s.viewLocked(actor, &items[i]); err == nil {
			if !matchesProjectedFilters(view, query) {
				continue
			}
			// Lists report whether source is readable but never dump it.
			view.Source = nil
			view.Answers = nil
			view.CurrentRevision.CaseResults = []CaseRecord{}
			view.CurrentRevision.CompileOutput = nil
			view.CurrentRevision.Progress = nil
			view.Revisions = []SubmissionRevision{view.CurrentRevision}
			out = append(out, view)
		}
	}
	sortSubmissionViews(out, query.Sort)
	total := len(out)
	page, size := query.Page, query.PageSize
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 50
	}
	start := total
	if page-1 <= total/size {
		start = (page - 1) * size
	}
	end := start + min(size, total-start)
	return out[start:end], total, nil
}

// AdminListPaged returns one metadata-only page across all submission kinds.
// Callers must authenticate the actor as an active platform administrator.
func (s *Service) AdminListPaged(actor uuid.UUID, query SubmissionQuery) ([]SubmissionView, int, error) {
	if s.db != nil {
		return s.adminListDatabase(query)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]SubmissionView, 0, len(s.items))
	for _, stored := range s.items {
		if stored.BatchID != uuid.Nil {
			continue
		}
		v, err := s.viewLocked(actor, stored)
		if err != nil {
			continue
		}
		if !matchesAdminListQuery(v, query) {
			continue
		}
		if query.RestrictedAdmin && v.ContestID != uuid.Nil {
			continue // fixture equivalent of fail-closed contest filtering
		}
		v.Source, v.Answers = nil, nil
		if query.RestrictedAdmin {
			v.SourceAvailable, v.CaseFilesAvailable, v.CanRejudge = false, false, false
			v.CodePermission = "none"
		}
		v.CurrentRevision.JobID, v.CurrentRevision.RunID = uuid.Nil, ""
		v.CurrentRevision.ProblemRevisionID, v.CurrentRevision.TestdataRevisionID = uuid.Nil, uuid.Nil
		v.CurrentRevision.SourceSHA256, v.CurrentRevision.Reason, v.CurrentRevision.Message = "", "", ""
		v.CurrentRevision.RequestedBy, v.CurrentRevision.IsOpenSource = uuid.Nil, false
		v.CurrentRevision.SubtaskResults, v.CurrentRevision.CaseResults = nil, nil
		v.CurrentRevision.CompileOutput, v.CurrentRevision.Progress = nil, nil
		v.Revisions = []SubmissionRevision{v.CurrentRevision}
		items = append(items, v)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].ID.String() > items[j].ID.String()
		}
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	total := len(items)
	page, size := query.Page, query.PageSize
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 50
	}
	if size > 100 {
		size = 100
	}
	start := total
	if page-1 <= total/size {
		start = min((page-1)*size, total)
	}
	end := min(start+size, total)
	return items[start:end], total, nil
}

func matchesAdminListQuery(v SubmissionView, q SubmissionQuery) bool {
	if q.Q != "" {
		needle := strings.ToLower(strings.TrimSpace(q.Q))
		if !strings.Contains(strings.ToLower(v.ProblemSlug), needle) && !strings.Contains(strings.ToLower(v.ProblemTitle), needle) && !strings.HasPrefix(strings.ToLower(v.ID.String()), needle) {
			return false
		}
	}
	if len(q.UserIDs) > 0 {
		found := false
		for _, id := range q.UserIDs {
			if v.UserID == id {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return matchesProjectedFilters(v, q)
}

// matchesProjectedFilters deliberately runs after authorization and contest
// projection: participant filters must not reveal a sealed final verdict.
func matchesProjectedFilters(view SubmissionView, query SubmissionQuery) bool {
	if len(query.Languages) > 0 {
		matched := false
		for _, language := range query.Languages {
			if view.Language == language {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if query.CreatedFrom != nil && view.CreatedAt.Before(*query.CreatedFrom) {
		return false
	}
	if query.CreatedBefore != nil && !view.CreatedAt.Before(*query.CreatedBefore) {
		return false
	}
	if len(query.Statuses) > 0 {
		status := string(view.CurrentRevision.VerdictCode)
		if view.ResultVisibility == "compile_only" {
			if view.CurrentRevision.CompilationFinishedAt == nil {
				status = string(view.CurrentRevision.Status)
			} else if view.CurrentRevision.CompilationStatus == "failed" {
				status = "compile_error"
			} else {
				status = "submitted"
			}
		} else if view.CurrentRevision.Status == SubmissionStatusQueued || view.CurrentRevision.Status == SubmissionStatusRunning {
			status = string(view.CurrentRevision.Status)
		}
		matched := false
		for _, candidate := range query.Statuses {
			if candidate == status {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// matchesQueryLocked applies the listing filters before the regular
// per-viewer visibility check (which always runs in viewLocked).
func (s *Service) matchesQueryLocked(actor uuid.UUID, stored *StoredSubmission, query SubmissionQuery) bool {
	if stored.BatchID != uuid.Nil {
		return false
	}
	if query.Scope == "mine" && stored.UserID != actor {
		if query.ContestID == uuid.Nil {
			return false
		}
		manage, _, shared, _, _ := s.submissionContestAccess(actor, query.ContestID, query.VirtualParticipationID)
		if !manage && !shared {
			return false
		}
	}
	if stored.Temporary && (query.Scope == "public" || query.Scope == "team" || query.ProblemSlug != "" || query.ContestID != uuid.Nil) {
		return false
	}
	if query.ProblemSlug != "" && stored.ProblemSlug != strings.ToLower(strings.TrimSpace(query.ProblemSlug)) {
		return false
	}
	if query.Q != "" {
		needle := strings.ToLower(strings.TrimSpace(query.Q))
		if !strings.Contains(strings.ToLower(stored.ProblemSlug), needle) &&
			!strings.Contains(strings.ToLower(stored.ProblemTitle), needle) &&
			!strings.HasPrefix(strings.ToLower(stored.ID.String()), needle) {
			return false
		}
	}
	if len(query.UserIDs) > 0 {
		hit := false
		for _, id := range query.UserIDs {
			if stored.UserID == id {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	if query.ContestID != uuid.Nil && stored.ContestID != query.ContestID {
		return false
	}
	if query.VirtualParticipationID != uuid.Nil {
		if stored.VirtualParticipationID != query.VirtualParticipationID {
			return false
		}
	} else if query.ContestID != uuid.Nil && stored.VirtualParticipationID != uuid.Nil {
		return false
	}
	// Outside scope=team, teamId means "team-subject submissions"; the
	// team scope below defines its own richer semantics.
	if query.TeamID != uuid.Nil && query.Scope != "team" && stored.TeamID != query.TeamID {
		return false
	}
	if query.Scope == "team" && (query.Subject == "personal" && stored.TeamID != uuid.Nil || query.Subject == "team" && stored.TeamID != query.TeamID) {
		return false
	}
	if query.Scope == "team" {
		// The team's complete in-team stream: team-subject submissions
		// plus personal-subject submissions authored by team members.
		// Other teams' records (even the caller's other teams) never leak.
		if stored.TeamID == query.TeamID {
			return true
		}
		return stored.TeamID == uuid.Nil && s.identities != nil &&
			s.identities.IsTeamMember(query.TeamID, stored.UserID)
	}
	if query.Scope != "public" {
		return true
	}
	// Contest submissions stay in personal/contest records, never the public plaza.
	if stored.ContestID != uuid.Nil {
		return false
	}
	return stored.Sharing.IsPublic && s.problems.CanID(actor, stored.ProblemID, problem.PermissionView)
}

// ProblemStats counts judged submissions per problem: submissionCount is
// every submission with a final verdict (status done/failed), acceptedCount
// those whose current verdict is accepted.
func (s *Service) ProblemStats() map[uuid.UUID]problem.ProblemStats {
	if s.db != nil {
		var v0 map[uuid.UUID]problem.ProblemStats
		err := s.runDatabase("", uuid.Nil, false, "ProblemStats", "", func(rows *Service) error { v0 = rows.ProblemStats(); return nil })
		if err != nil {
			panic(err)
		}
		return v0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[uuid.UUID]problem.ProblemStats{}
	for _, stored := range s.items {
		if stored.ContestID != uuid.Nil || stored.BatchID != uuid.Nil {
			continue
		}
		revision := stored.currentRevision()
		if revision.Status != SubmissionStatusDone && revision.Status != SubmissionStatusFailed {
			continue
		}
		stats := out[stored.ProblemID]
		stats.SubmissionCount++
		if revision.VerdictCode == "accepted" {
			stats.AcceptedCount++
		}
		out[stored.ProblemID] = stats
	}
	return out
}

// ProblemActorStatus reports the caller's solve state per problem:
// solved (any accepted) beats attempted (submitted without acceptance).
func (s *Service) ProblemActorStatus(actor uuid.UUID) map[uuid.UUID]string {
	if s.db != nil {
		var v0 map[uuid.UUID]string
		err := s.runDatabase("", actor, false, "ProblemActorStatus", "", func(rows *Service) error { v0 = rows.ProblemActorStatus(actor); return nil })
		if err != nil {
			panic(err)
		}
		return v0
	}

	out := map[uuid.UUID]string{}
	if actor == uuid.Nil {
		return out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, stored := range s.items {
		if stored.UserID != actor || stored.TeamID != uuid.Nil || stored.ContestID != uuid.Nil || stored.BatchID != uuid.Nil {
			continue
		}
		revision := stored.currentRevision()
		if revision.Status != SubmissionStatusDone && revision.Status != SubmissionStatusFailed {
			continue
		}
		if revision.VerdictCode == "accepted" {
			out[stored.ProblemID] = "solved"
		} else if _, exists := out[stored.ProblemID]; !exists {
			out[stored.ProblemID] = "attempted"
		}
	}
	return out
}

// ContestSubmission is the scoreboard feed record for one contest-linked
// submission, carrying its current verdict and score.
type ContestSubmission struct {
	ID          uuid.UUID
	UserID      uuid.UUID
	ProblemSlug string
	CreatedAt   time.Time
	Status      SubmissionStatus
	Verdict     string
	Score       float64
	VerdictCode string
	FinishedAt  *time.Time
	TotalTimeMS int64
}

// ContestSubmissions returns every submission linked to a contest in
// chronological order.  It backs the derived scoreboard; visibility
// filtering happens in the scoreboard layer, not here.
func (s *Service) ContestSubmissions(contestID uuid.UUID) []ContestSubmission {
	if s.db != nil {
		items, err := s.contestSubmissionsDatabase(contestID)
		if err != nil {
			panic(err)
		}
		return items
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]ContestSubmission, 0)
	for _, stored := range s.items {
		if stored.ContestID != contestID || stored.VirtualParticipationID != uuid.Nil {
			continue
		}
		current := stored.currentRevision()
		items = append(items, ContestSubmission{
			ID: stored.ID, UserID: stored.UserID, ProblemSlug: stored.ProblemSlug,
			CreatedAt: stored.CreatedAt, Status: current.Status, Verdict: current.Verdict,
			Score: current.Score, TotalTimeMS: current.TotalTimeMS,
			VerdictCode: VerdictCode(current.Verdict), FinishedAt: current.FinishedAt,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
	return items
}

// VirtualContestSubmissions returns every submission belonging to one virtual participation session.
func (s *Service) VirtualContestSubmissions(contestID, virtualID uuid.UUID) []ContestSubmission {
	if contestID == uuid.Nil || virtualID == uuid.Nil {
		return []ContestSubmission{}
	}
	if s.db != nil {
		items, err := s.virtualContestSubmissionsDatabase(contestID, virtualID)
		if err != nil {
			panic(err)
		}
		return items
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]ContestSubmission, 0)
	for _, stored := range s.items {
		if stored.ContestID != contestID || stored.VirtualParticipationID != virtualID {
			continue
		}
		current := stored.currentRevision()
		items = append(items, ContestSubmission{
			ID: stored.ID, UserID: stored.UserID, ProblemSlug: stored.ProblemSlug,
			CreatedAt: stored.CreatedAt, Status: current.Status, Verdict: current.Verdict,
			Score: current.Score, TotalTimeMS: current.TotalTimeMS,
			VerdictCode: VerdictCode(current.Verdict), FinishedAt: current.FinishedAt,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
	return items
}

func (s *Service) View(actor, id uuid.UUID) (SubmissionView, error) {
	if s.db != nil {
		var v0 SubmissionView
		var v1 error
		err := s.runDatabase(id.String(), actor, false, "View", "", func(rows *Service) error { v0, v1 = rows.View(actor, id); return v1 })
		if err != nil {
			return v0, err
		}
		return v0, v1
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, ok := s.items[id]
	if !ok {
		return SubmissionView{}, ErrSubmissionNotFound
	}
	return s.viewLocked(actor, stored)
}

func (s *Service) Result(actor, id uuid.UUID) (SubmissionView, error) {
	return s.View(actor, id)
}

func (s *Service) Rejudge(ctx context.Context, actor, id uuid.UUID, reason string, publish JobPublisher) (SubmissionView, error) {
	if s.db != nil {
		var view SubmissionView
		err := s.runDatabase(id.String(), actor, true, "Rejudge", reason, func(rows *Service) error {
			var err error
			view, err = rows.Rejudge(ctx, actor, id, reason, rows.captureJob)
			return err
		})
		if err == nil {
			s.publish(id, LiveEvent{Type: "submission.rejudge_queued", Data: view})
		}
		return view, err
	}

	if !validRevisionReason(reason) {
		return SubmissionView{}, ErrInvalidSubmission
	}
	// Snapshot the materialization dependencies before taking the service
	// lock: objectPipeline acquires the read lock and buildJob does storage
	// IO, neither of which may happen under the write lock.
	objects, storage, err := s.objectPipeline()
	if err != nil {
		return SubmissionView{}, err
	}
	s.mu.Lock()
	stored, ok := s.items[id]
	if !ok {
		s.mu.Unlock()
		return SubmissionView{}, ErrSubmissionNotFound
	}
	if stored.BatchID != uuid.Nil {
		s.mu.Unlock()
		return SubmissionView{}, ErrSubmissionForbidden
	}
	if stored.ContestID != uuid.Nil {
		manage, _, _, _, _ := s.submissionContestAccess(actor, stored.ContestID, stored.VirtualParticipationID)
		if !manage {
			s.mu.Unlock()
			return SubmissionView{}, ErrSubmissionForbidden
		}
	}
	if stored.ContestID == uuid.Nil && !s.canManageProblemID(actor, stored.ProblemID) && actor != stored.UserID && !s.identities.IsAdmin(actor) {
		s.mu.Unlock()
		return SubmissionView{}, ErrSubmissionForbidden
	}
	var detail problem.ProblemDetail
	var testdata problem.TestDataRevision
	if stored.temporary != nil {
		detail = problem.ProblemDetail{ProblemSummary: problem.ProblemSummary{CurrentRevision: stored.temporary.Revision}}
		testdata = stored.temporary.Testdata
	} else {
		detail, testdata, err = s.rejudgeInputs(actor, stored.ProblemSlug)
		if err == nil && detail.ID != stored.ProblemID {
			err = ErrSubmissionNotFound
		}
	}
	if err != nil {
		s.mu.Unlock()
		return SubmissionView{}, err
	}
	revision, job, err := s.prepareRejudge(ctx, actor, stored, reason, objects, storage, detail, testdata)
	if err != nil {
		s.mu.Unlock()
		return SubmissionView{}, err
	}
	if publish != nil {
		if err = publish(ctx, job); err != nil {
			s.mu.Unlock()
			return SubmissionView{}, ErrJudgeUnavailable
		}
	}
	s.appendRejudge(stored, revision)

	view, err := s.viewLocked(actor, stored)
	s.mu.Unlock()
	if err != nil {
		return SubmissionView{}, err
	}
	s.publish(id, LiveEvent{Type: "submission.rejudge_queued", Data: view})
	return view, nil
}

// StoredObject is the object-store identity of one materialized file.
// StoredObject is the object-store identity of one materialized file.
// Category/ProblemSlug ride along so problem-bound assets can be verified:
// fileId-reused judge assets must be testdata files of the very problem
// being judged (assets-category files are downloadable by any authenticated
// user and must never back secret code).
type StoredObject struct {
	OwnerID     uuid.UUID
	ID          string
	ObjectKey   string
	SHA256      string
	Bytes       int64
	Category    string
	ProblemSlug string
}

// ObjectStore is the private storage adapter used by the judge.  Every job
// payload — user sources, test data, checker/interactor/harness sources,
// headers and wrap fragments — is materialized here and referenced by uuid
// in the protocol v3 file table.  Public file downloads use the storage
// category policy at the API boundary.
type ObjectStore interface {
	Put(ctx context.Context, owner uuid.UUID, problemSlug string, content, contentType string) (StoredObject, error)
	Record(fileID string) (StoredObject, bool)
	// Get fetches full content; used for artifact reads, never job building.
	Get(ctx context.Context, fileID string) (string, error)
}

// JudgeArtifactScope pins an uploaded result object to one immutable run.
// CaseID is empty only for compileOutput.
type JudgeArtifactScope struct {
	JobID, RunID, CaseID, Kind, SHA256 string
	Attempt                            int
}

// ArtifactStore verifies worker-uploaded object metadata and registers all
// references in the result transaction. Implementations must not read object
// bodies while preparing a reference.
type ArtifactStore interface {
	PrepareJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, size int64, scope JudgeArtifactScope) (StoredObject, error)
	RegisterJudgeArtifacts(ctx context.Context, tx *sql.Tx, records []StoredObject) error
}

type JudgeArtifactReader interface {
	ReadJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, scope JudgeArtifactScope, maxBytes int64) ([]byte, error)
}

func (s *Service) SetArtifactStore(store ArtifactStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.artifactStore = store
}

// SetObjectStore attaches the MinIO-backed storage service.
func (s *Service) SetObjectStore(objects ObjectStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects = objects
}

// SetStorageInfo points published jobs at the object-store endpoint.  The
// worker carries its own credentials; only the non-secret pointer rides on
// each job.
func (s *Service) SetStorageInfo(endpoint, bucket string, useSSL bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storageInfo = &StorageEndpoint{Kind: "minio", Endpoint: endpoint, Bucket: bucket, UseSSL: useSSL}
}

// objectPipeline snapshots the materialization dependencies; job building
// performs storage IO and must not hold the service lock.
func (s *Service) objectPipeline() (ObjectStore, StorageEndpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.objects == nil || s.storageInfo == nil {
		return nil, StorageEndpoint{}, ErrJudgeUnavailable
	}
	return s.objects, *s.storageInfo, nil
}

func (s *Service) ApplyResult(result JobResult) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.ApplyResultContext(ctx, result)
}

func (s *Service) ApplyResultContext(ctx context.Context, result JobResult) error {
	finished, err := s.resultAlreadyFinished(ctx, result)
	if err != nil {
		return err
	}
	if finished {
		return nil
	}
	records, err := s.prepareResultArtifacts(ctx, result)
	if err != nil {
		return err
	}
	if s.db != nil {
		var submissionID uuid.UUID
		err := s.runDatabase(result.JobID, uuid.Nil, true, "ApplyResult", "judge result", func(rows *Service) error {
			jobID, e := uuid.Parse(result.JobID)
			if e != nil {
				return ErrInvalidSubmission
			}
			stored := rows.items[rows.byJob[jobID]]
			if stored == nil {
				return ErrSubmissionNotFound
			}
			for _, revision := range stored.revisions {
				if revision.JobID == jobID {
					if revision.RunID != result.RunID {
						return ErrInvalidSubmission
					}
					if revision.FinishedAt != nil {
						return nil
					}
				}
			}
			if err := rows.ApplyResult(result); err != nil {
				return err
			}
			if len(records) > 0 {
				if rows.artifactStore == nil {
					return ErrJudgeUnavailable
				}
				// A problem slug may be renamed between the preflight Stat and
				// this transaction. runDatabase projected the current slug into
				// this pinned submission; register against that value atomically.
				for i := range records {
					records[i].OwnerID = stored.UserID
					records[i].ProblemSlug = stored.ProblemSlug
				}
				if err := rows.artifactStore.RegisterJudgeArtifacts(ctx, rows.tx, records); err != nil {
					return err
				}
			}
			if stored.BatchID != uuid.Nil {
				if err := syncBatchSubmissionResult(rows.tx, stored); err != nil {
					return err
				}
			}
			submissionID = stored.ID
			return nil
		})
		if err == nil && submissionID != uuid.Nil {
			s.publish(submissionID, LiveEvent{Type: "submission.updated"})
		}
		return err
	}

	jobID, err := uuid.Parse(result.JobID)
	if err != nil {
		return ErrInvalidSubmission
	}
	s.mu.Lock()
	id, ok := s.byJob[jobID]
	if !ok {
		s.mu.Unlock()
		return ErrSubmissionNotFound
	}
	stored := s.items[id]
	for i := range stored.revisions {
		if stored.revisions[i].JobID != jobID {
			continue
		}
		if result.RunID != stored.revisions[i].RunID || result.Attempt != stored.revisions[i].RevisionNo || !validJobResult(result, stored.revisions[i].ExpectedCaseIDs) {
			s.mu.Unlock()
			return ErrInvalidSubmission
		}
		now := time.Now().UTC()
		if isAdminTerminationResult(result) {
			finishAdminTerminatedRevision(&stored.revisions[i], now)
			stored.UpdatedAt = now
			break
		}
		stored.revisions[i].Status = statusFromVerdict(result.Verdict)
		stored.revisions[i].Verdict = normalizeVerdict(result.Verdict)
		stored.revisions[i].VerdictCode = VerdictCode(result.Verdict)
		stored.revisions[i].Message = result.Message
		if stored.revisions[i].Message == "" && (VerdictCode(result.Verdict) == "system_error" || VerdictCode(result.Verdict) == "uke" || VerdictCode(result.Verdict) == "compile_error") {
			for _, c := range result.CaseResults {
				if c.Message != "" {
					stored.revisions[i].Message = c.Message
					break
				}
			}
		}
		stored.revisions[i].Score = result.Score
		stored.revisions[i].TotalTimeMS = result.TotalTimeMS
		stored.revisions[i].PeakMemoryKB = result.PeakMemoryKB
		stored.revisions[i].CaseResults = s.caseRecordsFromResultLocked(stored.ID, stored.revisions[i].scoreMeta, result.CaseResults)
		s.linkResultArtifactsLocked(stored.ID, result)
		if snapshot := stored.revisions[i].scoreMeta; snapshot != nil {
			total := snapshot.TotalMax
			stored.revisions[i].MaxScore = &total
			casePoints := map[string]float64{}
			caseVerdicts := map[string]string{}
			for _, record := range stored.revisions[i].CaseResults {
				casePoints[record.CaseID] = record.Score
				caseVerdicts[record.CaseID] = record.VerdictCode
			}
			partialCases := map[string]bool{}
			for _, report := range result.CaseResults {
				if VerdictCode(report.Verdict) == "accepted" && report.Score < 100 {
					partialCases[report.CaseID] = true
				}
			}
			subtasks := aggregateSubtasks(snapshot, casePoints, caseVerdicts, partialCases)
			stored.revisions[i].SubtaskResults = subtasks
			// Headline score: Σ subtask points under the pinned snapshot,
			// so score and maxScore stay self-consistent even for custom
			// (non-100) score totals.  The worker's percentage total is
			// otherwise equivalent whenever the full score is 100.
			score := 0.0
			for _, subtask := range subtasks {
				score += subtask.Score
			}
			stored.revisions[i].Score = score
		}
		if stored.revisions[i].VerdictCode == "compile_error" {
			if result.CompileFile != nil {
				if fileID, parseErr := uuid.Parse(result.CompileFile.ID); parseErr == nil {
					stored.revisions[i].CompileOutput = &Artifact{FileID: fileID, Bytes: result.CompileFile.Bytes}
				}
			}
			if stored.revisions[i].CompilationFinishedAt == nil {
				stored.revisions[i].CompilationFinishedAt = &now
				stored.revisions[i].CompilationStatus = "failed"
			}
		}
		stored.revisions[i].FinishedAt = &now
		stored.revisions[i].partialCases = nil
		if progress := stored.revisions[i].Progress; progress != nil {
			finished := *progress
			finished.Phase, finished.Completed = "finished", finished.Total
			stored.revisions[i].Progress = &finished
		}
		stored.UpdatedAt = now

		break
	}
	s.mu.Unlock()
	s.publish(id, LiveEvent{Type: "submission.updated"})
	return nil
}

func (s *Service) resultAlreadyFinished(ctx context.Context, result JobResult) (bool, error) {
	if s.db != nil {
		var raw []byte
		err := s.db.QueryRowContext(ctx, `SELECT data->'revision' FROM judge.revisions WHERE data->'revision'->>'jobId'=$1 AND deleted_at IS NULL`, result.JobID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var revision SubmissionRevision
		if err := json.Unmarshal(raw, &revision); err != nil {
			return false, err
		}
		return revision.RunID == result.RunID && revision.FinishedAt != nil, nil
	}
	jobID, err := uuid.Parse(result.JobID)
	if err != nil {
		return false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored := s.items[s.byJob[jobID]]
	if stored == nil {
		return false, nil
	}
	for _, revision := range stored.revisions {
		if revision.JobID == jobID && revision.RunID == result.RunID {
			return revision.FinishedAt != nil, nil
		}
	}
	return false, nil
}

func (s *Service) linkResultArtifactsLocked(submissionID uuid.UUID, result JobResult) {
	if s.artifacts == nil {
		s.artifacts = map[uuid.UUID]storedArtifact{}
	}
	link := func(ref *ArtifactRef) {
		if ref == nil {
			return
		}
		if id, err := uuid.Parse(ref.ID); err == nil {
			s.artifacts[id] = storedArtifact{SubmissionID: submissionID}
		}
	}
	link(result.CompileFile)
	for _, item := range result.CaseResults {
		link(item.OutputFile)
		link(item.FeedFile)
		link(item.StageAOutputFile)
		link(item.StderrFile)
		link(item.CheckerOutputFile)
	}
}

// prepareResultArtifacts verifies every worker reference and pins its storage
// metadata to the submission/run before the persistence transaction starts.
func (s *Service) prepareResultArtifacts(ctx context.Context, result JobResult) ([]StoredObject, error) {
	type refTask struct {
		ref   *ArtifactRef
		scope JudgeArtifactScope
		limit int64
	}
	var tasks []refTask
	if result.CompileFile != nil {
		tasks = append(tasks, refTask{result.CompileFile, JudgeArtifactScope{JobID: result.JobID, RunID: result.RunID, Attempt: result.Attempt, Kind: "compileOutput", SHA256: result.CompileFile.SHA256}, 64 << 20})
	}
	for _, item := range result.CaseResults {
		for _, entry := range []struct {
			ref   *ArtifactRef
			kind  string
			limit int64
		}{
			{item.OutputFile, "output", 512 << 20}, {item.FeedFile, "feed", 512 << 20},
			{item.StageAOutputFile, "stageAOutput", 512 << 20}, {item.StderrFile, "stderr", 512 << 20},
			{item.CheckerOutputFile, "checkerOutput", 512 << 20},
		} {
			if entry.ref != nil {
				tasks = append(tasks, refTask{entry.ref, JudgeArtifactScope{JobID: result.JobID, RunID: result.RunID, Attempt: result.Attempt, CaseID: item.CaseID, Kind: entry.kind, SHA256: entry.ref.SHA256}, entry.limit})
			}
		}
	}
	if len(tasks) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(tasks))
	for i := range tasks {
		ref := tasks[i].ref
		if ref.Bytes < 0 || ref.Bytes > tasks[i].limit || !sha256Pattern.MatchString(ref.SHA256) {
			return nil, fmt.Errorf("%w: invalid %s metadata", ErrInvalidArtifactReference, tasks[i].scope.Kind)
		}
		id, err := uuid.Parse(ref.ID)
		if err != nil || id.String() != strings.ToLower(ref.ID) {
			return nil, fmt.Errorf("%w: invalid %s id", ErrInvalidArtifactReference, tasks[i].scope.Kind)
		}
		if _, ok := seen[ref.ID]; ok {
			return nil, fmt.Errorf("%w: ids must be unique", ErrInvalidArtifactReference)
		}
		seen[ref.ID] = struct{}{}
	}
	if s.artifactStore == nil {
		return nil, ErrJudgeUnavailable
	}
	var owner uuid.UUID
	var slug string
	if s.db != nil {
		jobID, err := uuid.Parse(result.JobID)
		if err != nil {
			return nil, ErrInvalidSubmission
		}
		var queuedRaw []byte
		err = s.db.QueryRowContext(ctx, `SELECT data FROM judge.outbox WHERE id=$1 AND deleted_at IS NULL`, jobID.String()).Scan(&queuedRaw)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrSubmissionNotFound
			}
			return nil, err
		}
		var queued queuedJob
		if err := json.Unmarshal(queuedRaw, &queued); err != nil {
			return nil, err
		}
		if queued.Sample {
			return nil, ErrSubmissionNotFound
		}
		if queued.Job.RunID != result.RunID || queued.Job.Attempt != result.Attempt || !validJobResult(result, testCaseIDs(queued.Job.Tests)) {
			return nil, fmt.Errorf("%w: result identity or case scope mismatch", ErrInvalidArtifactReference)
		}
		if !validArtifactKinds(queued.Job, result) {
			return nil, fmt.Errorf("%w: result artifact kind does not match job", ErrInvalidArtifactReference)
		}
		owner, slug, err = s.resultArtifactOwnerSlug(ctx, result.JobID)
		if err != nil {
			return nil, err
		}
	} else {
		jobID, err := uuid.Parse(result.JobID)
		if err != nil {
			return nil, ErrInvalidSubmission
		}
		s.mu.RLock()
		stored := s.items[s.byJob[jobID]]
		if stored == nil {
			s.mu.RUnlock()
			return nil, ErrSubmissionNotFound
		}
		var expected []string
		for _, rev := range stored.revisions {
			if rev.JobID == jobID {
				expected = append([]string(nil), rev.ExpectedCaseIDs...)
				break
			}
		}
		if !validJobResult(result, expected) {
			s.mu.RUnlock()
			return nil, fmt.Errorf("%w: result identity or case scope mismatch", ErrInvalidArtifactReference)
		}
		owner, slug = stored.UserID, stored.ProblemSlug
		s.mu.RUnlock()
	}
	records := make([]StoredObject, 0, len(tasks))
	for _, task := range tasks {
		if (task.scope.Kind == "output" || task.scope.Kind == "feed" || task.scope.Kind == "stageAOutput") && task.ref.Bytes > 512<<20 {
			return nil, fmt.Errorf("%w: artifact exceeds global bound", ErrInvalidArtifactReference)
		}
		record, err := s.artifactStore.PrepareJudgeArtifact(ctx, task.ref.ID, owner, slug, task.ref.Bytes, task.scope)
		if err != nil {
			return nil, err
		}
		if record.ID != task.ref.ID || record.Bytes != task.ref.Bytes || record.SHA256 != task.ref.SHA256 {
			return nil, fmt.Errorf("%w: %s metadata mismatch", ErrInvalidArtifactReference, task.scope.Kind)
		}
		records = append(records, record)
	}
	return records, nil
}

func validArtifactKinds(job Job, result JobResult) bool {
	communicationMode := ""
	if job.Config.Communication != nil {
		communicationMode = job.Config.Communication.Mode
	}
	for _, item := range result.CaseResults {
		if item.FeedFile != nil && job.ProblemType != "interactive" && !(job.ProblemType == "communication" && communicationMode == "single_source") {
			return false
		}
		if item.StageAOutputFile != nil && !(job.ProblemType == "communication" && (communicationMode == "dual_source" || communicationMode == "shared_source")) {
			return false
		}
		if item.StderrFile != nil && job.ProblemType == "output_only" {
			return false
		}
	}
	if result.CompileFile != nil && VerdictCode(result.Verdict) != "compile_error" {
		return false
	}
	return true
}

func (s *Service) resultArtifactOwnerSlug(ctx context.Context, jobID string) (uuid.UUID, string, error) {
	if s.db != nil {
		var owner uuid.UUID
		var slug string
		err := s.db.QueryRowContext(ctx, `SELECT (s.data->'submission'->>'userId')::uuid,COALESCE(p.slug,NULLIF(s.data->'submission'->>'problemSlug',''),'') FROM judge.jobs j JOIN judge.submissions s ON s.id=j.parent_id AND s.deleted_at IS NULL LEFT JOIN problem.problems p ON p.id=NULLIF(s.data->'submission'->>'problemId','')::uuid WHERE j.id=$1 AND j.deleted_at IS NULL`, jobID).Scan(&owner, &slug)
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, "", ErrSubmissionNotFound
		}
		return owner, slug, err
	}
	id, err := uuid.Parse(jobID)
	if err != nil {
		return uuid.Nil, "", ErrInvalidSubmission
	}
	s.mu.RLock()
	stored := s.items[s.byJob[id]]
	if stored == nil {
		s.mu.RUnlock()
		return uuid.Nil, "", ErrSubmissionNotFound
	}
	owner, slug := stored.UserID, stored.ProblemSlug
	s.mu.RUnlock()
	return owner, slug, nil
}

// ApplyResultMessage applies one decoded result XADD message.
func (s *Service) ApplyResultMessage(values map[string]any) error {
	result, err := DecodeResult(values)
	if err != nil {
		return err
	}
	return s.ApplyResult(result)
}

func (s *Service) Subscribe(actor, id uuid.UUID) (<-chan LiveEvent, func(), error) {
	if _, err := s.View(actor, id); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	sub := subscriber{id: s.nextSubID + 1, out: make(chan LiveEvent, 8)}
	s.nextSubID = sub.id
	// Subscribers are stored on the submission in future versions; the current
	// implementation keeps a global slice in extension map below.
	s.addSubscriberLocked(id, sub)
	s.mu.Unlock()
	cancel := func() {
		s.mu.Lock()
		s.removeSubscriberLocked(id, sub.id)
		s.mu.Unlock()
	}
	return sub.out, cancel, nil
}

func (s *Service) addSubscriberLocked(id uuid.UUID, sub subscriber) {
	if s.subscribers[id] == nil {
		s.subscribers[id] = map[int64]subscriber{}
	}
	s.subscribers[id][sub.id] = sub
}

func (s *Service) removeSubscriberLocked(id uuid.UUID, subscriberID int64) {
	if subs := s.subscribers[id]; subs != nil {
		if sub, ok := subs[subscriberID]; ok {
			close(sub.out)
			delete(subs, subscriberID)
		}
		if len(subs) == 0 {
			delete(s.subscribers, id)
		}
	}
}

func submissionCodeBytes(source, partnerSource string, answers []SubmittedAnswer) int64 {
	total := int64(len(source)) + int64(len(partnerSource))
	for _, ans := range answers {
		if ans.Bytes > 0 {
			total += ans.Bytes
		}
	}
	return total
}

func (s *Service) viewLocked(actor uuid.UUID, stored *StoredSubmission) (SubmissionView, error) {
	if !s.canViewSubmission(actor, stored) {
		return SubmissionView{}, ErrSubmissionForbidden
	}
	canSeeCode := s.canSeeCode(actor, stored)
	view := SubmissionView{
		CanEditSharing: stored.BatchID == uuid.Nil && actor == stored.UserID && !stored.Temporary && stored.ContestID == uuid.Nil,
		Submission:     stored.Submission, SourceAvailable: canSeeCode,
		CodePermission:   s.codePermission(actor, stored, canSeeCode),
		CurrentRevision:  stored.currentRevision(),
		Revisions:        append([]SubmissionRevision(nil), stored.revisions...),
		ResultVisibility: "full", CaseFilesAvailable: true, CanRejudge: stored.BatchID == uuid.Nil,
	}
	canReadOutput := true
	if !stored.Temporary && stored.ContestID == uuid.Nil {
		canReadOutput = s.problems.CanDownloadSubmissionTestdataIDTx(s.tx, actor, stored.ProblemID)
	}
	currentRevisionID := view.CurrentRevision.ID
	// Views and queued SSE notifications must not share mutable progress rows.
	for i := range view.Revisions {
		view.Revisions[i].CaseResults = append([]CaseRecord(nil), view.Revisions[i].CaseResults...)
		for j := range view.Revisions[i].CaseResults {
			record := &view.Revisions[i].CaseResults[j]
			if !canReadOutput && (record.VerdictCode == "runtime_error" || record.Verdict == "runtime_error") {
				record.Message = ""
			}
			if record.Artifacts != nil {
				artifacts := *record.Artifacts
				record.Artifacts = &artifacts
				if !canReadOutput {
					artifacts.Output = nil
					artifacts.StageAOutput = nil
					artifacts.Stderr = nil
					artifacts.Feed = nil
				}
			}
			view.Revisions[i].MaxTimeMS = max(view.Revisions[i].MaxTimeMS, record.TimeMS)
		}
		if !canReadOutput && (view.Revisions[i].VerdictCode == "runtime_error" || view.Revisions[i].Verdict == "runtime_error") {
			view.Revisions[i].Message = ""
		}
		if view.Revisions[i].ID == currentRevisionID {
			view.CurrentRevision = view.Revisions[i]
		}
	}
	if view.CodeBytes == 0 {
		view.CodeBytes = submissionCodeBytes(stored.source, stored.partnerSource, stored.answers)
	}
	if canSeeCode {
		view.Answers = append([]SubmittedAnswer(nil), stored.answers...)
		source := stored.source
		view.Source = &source
	}
	s.projectContestView(actor, &view)
	return view, nil
}

func (s *Service) canViewSubmission(actor uuid.UUID, stored *StoredSubmission) bool {
	if stored.BatchID != uuid.Nil {
		if s.identities != nil && s.identities.IsAdmin(actor) {
			return true
		}
		if policy, ok := s.contestVisibility.(contestBatchAccessPolicy); ok && stored.batchContestID != uuid.Nil {
			owner := stored.batchOwnerID
			if owner == uuid.Nil {
				owner = stored.UserID
			}
			return policy.CanReadContestBatch(actor, stored.batchContestID, owner, time.Now().UTC())
		}
		return false
	}
	if stored.Temporary {
		return actor == stored.UserID || s.identities.IsAdmin(actor)
	}
	if stored.ContestID != uuid.Nil {
		manage, _, shared, _, activeEntitlement := s.submissionContestAccess(actor, stored.ContestID, stored.VirtualParticipationID)
		return manage || shared || actor == stored.UserID && activeEntitlement
	}
	if actor == stored.UserID || s.identities.IsAdmin(actor) {
		return true
	}
	if !s.problems.CanID(actor, stored.ProblemID, problem.PermissionView) {
		return false
	}
	return stored.Sharing.IsPublic || s.canManageProblemID(actor, stored.ProblemID)
}

func (s *Service) canSeeCode(actor uuid.UUID, stored *StoredSubmission) bool {
	if stored.BatchID != uuid.Nil {
		return s.canViewSubmission(actor, stored)
	}
	if stored.ContestID != uuid.Nil {
		manage, _, _, _, _ := s.submissionContestAccess(actor, stored.ContestID, stored.VirtualParticipationID)
		return manage || actor == stored.UserID
	}
	return actor == stored.UserID || s.identities.IsAdmin(actor) || stored.Sharing.IsPublic && stored.Sharing.IsOpenSource && s.problems.CanID(actor, stored.ProblemID, problem.PermissionView)
}

func (s *Service) canManageProblem(actor uuid.UUID, slug string) bool {
	return s.problems.Can(actor, slug, problem.PermissionEdit)
}

func (s *Service) canManageProblemID(actor, problemID uuid.UUID) bool {
	return problemID != uuid.Nil && s.problems.CanID(actor, problemID, problem.PermissionEdit)
}

func (stored *StoredSubmission) currentRevision() SubmissionRevision {
	for _, revision := range stored.revisions {
		if revision.ID == stored.CurrentRevisionID {
			return revision
		}
	}
	if len(stored.revisions) != 0 {
		return stored.revisions[len(stored.revisions)-1]
	}
	return SubmissionRevision{}
}

// problemTitle picks the primary-locale title for list rendering.
func problemTitle(detail problem.ProblemDetail) string {
	for _, locale := range detail.CurrentRevision.Branches {
		if locale.Title != "" {
			return locale.Title
		}
	}
	return ""
}

// materializer accumulates the job's file table, deduplicating by storage
// file id (reused uploaded assets) and uploading inline text as new objects.
type materializer struct {
	temporary bool
	objects   ObjectStore
	owner     uuid.UUID
	slug      string
	entries   []File
	byID      map[string]File
}

func newMaterializer(objects ObjectStore, owner uuid.UUID, slug string) *materializer {
	return &materializer{objects: objects, owner: owner, slug: slug, byID: map[string]File{}}
}

func (m *materializer) add(object StoredObject, kind string) (File, error) {
	file := File{ID: object.ID, Kind: kind, ObjectKey: object.ObjectKey, SHA256: object.SHA256, Bytes: object.Bytes}
	if existing, ok := m.byID[object.ID]; ok {
		// The same uploaded asset may back several roles; the first kind
		// wins and later references reuse it via their own entries.
		if existing != file && existing.Kind != kind {
			return File{}, ErrInvalidSubmission
		}
		return existing, nil
	}
	m.entries = append(m.entries, file)
	m.byID[file.ID] = file
	return file, nil
}

// text uploads inline content as a fresh object.
func (m *materializer) text(ctx context.Context, content, kind, contentType string) (string, error) {
	object, err := m.objects.Put(ctx, m.owner, m.slug, content, contentType)
	if err != nil {
		return "", ErrJudgeUnavailable
	}
	if _, err := m.add(object, kind); err != nil {
		return "", err
	}
	return object.ID, nil
}

// judgeAsset adapts the typed problem-side asset onto the materializer.
func (m *materializer) judgeAsset(ctx context.Context, asset problem.JudgeAsset, kind, contentType string) (string, error) {
	text := ""
	if asset.Text != nil {
		text = *asset.Text
	}
	return m.asset(ctx, problem.Asset{Text: text, FileID: asset.FileID}, kind, contentType)
}

// asset materializes an authored asset: an uploaded file id is reused from
// the registry (no re-upload, no content read), but only if it is a testdata
// file bound to this problem — other categories (notably assets, which any
// authenticated user may download) must never back problem code.  Inline
// text is uploaded fresh.
func (m *materializer) asset(ctx context.Context, asset problem.Asset, kind, contentType string) (string, error) {
	if asset.FileID != uuid.Nil {
		if asset.Text != "" {
			return "", ErrInvalidSubmission
		}
		object, ok := m.objects.Record(asset.FileID.String())
		// 合法来源：本题的 testdata 文件或本题文件空间（problem_file，
		// 左侧文件树——测试点可引用树内文件）里的文件；其余类别拒绝。
		if m.temporary {
			if pinned, available := m.objects.(interface {
				PinnedRecord(string) (StoredObject, bool)
			}); available {
				object, ok = pinned.PinnedRecord(asset.FileID.String())
			}
		}
		allowed := object.ProblemSlug == m.slug && (object.Category == "testdata" || object.Category == "problem_file")
		if m.temporary {
			allowed = object.Category == "userdata" && object.OwnerID == m.owner
		}
		if !ok || !allowed {
			return "", ErrInvalidSubmission
		}
		if _, err := m.add(object, kind); err != nil {
			return "", err
		}
		return object.ID, nil
	}
	return m.text(ctx, asset.Text, kind, contentType)
}

// buildJob assembles the protocol v3 job for one submission revision.  Every
// payload — user source(s), per-case input/answer, checker.cpp,
// interactor.cpp, harness, headers and wrap fragments — is materialized into
// the object store and referenced by uuid in the file table; nothing is
// written to the API host's filesystem.
func buildJob(ctx context.Context, objects ObjectStore, storage StorageEndpoint, stored *StoredSubmission, problemRevision problem.Revision, testdata problem.TestDataRevision, revision SubmissionRevision, source, partnerSource, languageOptions string) (Job, error) {
	language, ok := WireLanguage(stored.Language)
	if !ok && problemRevision.TypeCode != "output_only" {
		return Job{}, ErrUnsupportedLanguage
	}
	judgeConfig, err := problem.ParseJudgeConfig(problemRevision.TypeConfig)
	if err != nil || problem.ValidateJudgeConfig(problemRevision.TypeCode, judgeConfig) != nil {
		return Job{}, ErrInvalidSubmission
	}
	dualCommunication := judgeConfig.Communication != nil && judgeConfig.Communication.Mode == "dual_source"
	m := newMaterializer(objects, stored.UserID, stored.ProblemSlug)
	m.temporary = stored.Temporary
	job := Job{
		JobID: revision.JobID.String(), SubmissionID: stored.ID.String(),
		RunID: uuid.NewString(), Attempt: revision.RevisionNo, ProblemID: stored.ProblemID.String(),
		ProblemType:     problemRevision.TypeCode,
		Language:        language,
		LanguageVersion: problem.WireLanguageVersion(stored.Language),
		LanguageOptions: languageOptions,
		Storage:         storage,
		Limits: Limits{
			CPUMs: int64(problemRevision.TimeLimitMS), WallMs: int64(problemRevision.TimeLimitMS * 2),
			// Protocol memory limit is bytes; problem limits are KB.
			MemoryBytes: int64(problemRevision.MemoryLimitKB) * 1024, OutputBytes: 64 * 1024 * 1024,
			Processes: 64,
		},
	}
	if stored.Temporary {
		job.ProblemID = stored.ID.String()
	}
	job.Sources = []Source{}
	if job.ProblemType != "output_only" {
		var mainID string
		var err error
		if stored.Temporary {
			if stored.temporary == nil {
				return Job{}, ErrInvalidSubmission
			}
			if stored.temporary.SourceFileID != uuid.Nil {
				mainID, err = m.asset(ctx, problem.Asset{FileID: stored.temporary.SourceFileID}, "source", "text/plain; charset=utf-8")
			} else {
				mainID, err = m.text(ctx, source, "source", "text/plain; charset=utf-8")
			}
		} else {
			mainID, err = m.text(ctx, source, "source", "text/plain; charset=utf-8")
		}
		if err != nil {
			return Job{}, err
		}
		mainEntry := Source{Role: SourceRoleMain, FileID: mainID}
		if dualCommunication && judgeConfig.Communication.Main != nil {
			if id, err := m.judgeAsset(ctx, *judgeConfig.Communication.Main.Prepend, FileWrap, "text/plain; charset=utf-8"); judgeConfig.Communication.Main.Prepend != nil && err == nil {
				mainEntry.PrependFileID = id
			} else if judgeConfig.Communication.Main.Prepend != nil && err != nil {
				return Job{}, err
			}
			if id, err := m.judgeAsset(ctx, *judgeConfig.Communication.Main.Append, FileWrap, "text/plain; charset=utf-8"); judgeConfig.Communication.Main.Append != nil && err == nil {
				mainEntry.AppendFileID = id
			} else if judgeConfig.Communication.Main.Append != nil && err != nil {
				return Job{}, err
			}
		}
		job.Sources = append(job.Sources, mainEntry)
		if dualCommunication {
			partnerID, err := m.text(ctx, partnerSource, "source", "text/plain; charset=utf-8")
			if err != nil {
				return Job{}, err
			}
			partnerEntry := Source{Role: SourceRolePartner, FileID: partnerID}
			if judgeConfig.Communication.Partner != nil {
				if id, err := m.judgeAsset(ctx, *judgeConfig.Communication.Partner.Prepend, FileWrap, "text/plain; charset=utf-8"); judgeConfig.Communication.Partner.Prepend != nil && err == nil {
					partnerEntry.PrependFileID = id
				} else if judgeConfig.Communication.Partner.Prepend != nil && err != nil {
					return Job{}, err
				}
				if id, err := m.judgeAsset(ctx, *judgeConfig.Communication.Partner.Append, FileWrap, "text/plain; charset=utf-8"); judgeConfig.Communication.Partner.Append != nil && err == nil {
					partnerEntry.AppendFileID = id
				} else if judgeConfig.Communication.Partner.Append != nil && err != nil {
					return Job{}, err
				}
			}
			job.Sources = append(job.Sources, partnerEntry)
		}
	}
	_, submissionNames := problem.OutputFiles(testdata)
	submitted := map[string]string{}
	if job.ProblemType == "output_only" {
		job.Language, job.LanguageVersion, job.LanguageOptions = "", "", ""
		for _, file := range stored.answers {
			object, ok := objects.Record(file.FileID)
			if !ok || object.SHA256 != file.SHA256 || object.Bytes != file.Bytes {
				return Job{}, ErrInvalidSubmission
			}
			if _, err := m.add(object, "source"); err != nil {
				return Job{}, err
			}
			submitted[file.Name] = file.FileID
		}
	}
	baseLimits := job.Limits
	// Include every subtask in the same batch. The stable ordering fixes case
	// numbering; the Worker need not wait for prerequisites before starting.
	for _, group := range topoOrderGroups(testdata.Groups) {
		// 组级时空覆盖（0 = 继承题目修订）；同一组内所有测试点共用。
		groupLimits := baseLimits
		if group.TimeLimitMS > 0 {
			groupLimits.CPUMs = int64(group.TimeLimitMS)
			groupLimits.WallMs = int64(group.TimeLimitMS * 2)
		}
		if group.MemoryLimitKB > 0 {
			groupLimits.MemoryBytes = int64(group.MemoryLimitKB) * 1024
		}
		limitsOverride := group.TimeLimitMS > 0 || group.MemoryLimitKB > 0
		scoring := "sum"
		if group.ScoringType == "group_min" {
			scoring = "min"
		}
		for _, testCase := range group.Cases {
			var recordInteraction *bool
			if value, ok := testCase.Config["recordInteraction"].(bool); ok {
				recordInteraction = &value
			}
			remoteCase := Test{
				RecordInteraction: recordInteraction,
				CaseID:            testCase.ID.String(),
				Group:             group.Ordinal, Scoring: scoring,
			}
			if job.ProblemType == "output_only" {
				// A later publication may require files that this immutable
				// submission never contained. The worker grades those cases WA.
				remoteCase.Submission = submitted[submissionNames[testCase.ID.String()]]
			}
			if deps := groupDependsOnOrdinals(group, testdata.Groups); len(deps) > 0 {
				remoteCase.DependsOn = deps
			}
			if limitsOverride {
				override := groupLimits
				remoteCase.Limits = &override
			}
			if assetPresent(testCase.Input) {
				id, err := m.asset(ctx, testCase.Input, "input", "text/plain; charset=utf-8")
				if err != nil {
					return Job{}, err
				}
				remoteCase.Input = id
			}
			if assetPresent(testCase.ExpectedOutput) {
				id, err := m.asset(ctx, testCase.ExpectedOutput, "answer", "text/plain; charset=utf-8")
				if err != nil {
					return Job{}, err
				}
				remoteCase.Answer = id
			}
			job.Tests = append(job.Tests, remoteCase)
		}
	}
	if err := applyJobConfig(ctx, m, &job, judgeConfig); err != nil {
		return Job{}, err
	}
	job.Files = m.entries
	if err := job.Validate(); err != nil {
		return Job{}, err
	}
	return job, nil
}

// topoOrderGroups 返回按依赖拓扑序排列的组（Kahn）。循环依赖（SCC）
// 成员会被拆开但保持相邻——执行侧即使逐点跑，环内任何一点失败也会由
// 计分侧的 fixpoint 门控把整环与下游全部清零。
func topoOrderGroups(groups []problem.Group) []problem.Group {
	// i 依赖的组集合（依赖者先跑）。
	deps := make([][]int, len(groups))
	for i, group := range groups {
		seen := map[int]bool{}
		for _, dep := range group.DependencyGroupIDs {
			for j, other := range groups {
				if other.ID == dep && i != j && !seen[j] {
					seen[j] = true
					deps[i] = append(deps[i], j)
					break
				}
			}
		}
	}
	children := make([][]int, len(groups))
	remaining := make([]int, len(groups))
	for i, js := range deps {
		remaining[i] = len(js)
		for _, j := range js {
			children[j] = append(children[j], i)
		}
	}
	queue := make([]int, 0, len(groups))
	for i := range groups {
		if remaining[i] == 0 {
			queue = append(queue, i)
		}
	}
	sortInts(queue)
	order := make([]int, 0, len(groups))
	enqueued := make([]bool, len(groups))
	for len(queue) > 0 {
		i := queue[0]
		queue = queue[1:]
		order = append(order, i)
		for _, next := range children[i] {
			remaining[next]--
			if remaining[next] == 0 && !enqueued[next] {
				enqueued[next] = true
				queue = append(queue, next)
			}
		}
		sortInts(queue)
	}
	if len(order) < len(groups) {
		// 循环依赖：剩余节点（SCC 及其上游）按原序接在尾部。
		inOrder := map[int]bool{}
		for _, i := range order {
			inOrder[i] = true
		}
		for i := range groups {
			if !inOrder[i] {
				order = append(order, i)
			}
		}
	}
	out := make([]problem.Group, len(groups))
	for pos, i := range order {
		out[pos] = groups[i]
	}
	return out
}

func sortInts(values []int) {
	for a := 1; a < len(values); a++ {
		for b := a; b > 0 && values[b] < values[b-1]; b-- {
			values[b], values[b-1] = values[b-1], values[b]
		}
	}
}

// groupDependsOnOrdinals 把组依赖 ID 解析为被依赖组的 1 起序号列表。
func groupDependsOnOrdinals(group problem.Group, groups []problem.Group) []int {
	var out []int
	for _, dep := range group.DependencyGroupIDs {
		for _, other := range groups {
			if other.ID == dep {
				out = append(out, other.Ordinal)
				break
			}
		}
	}
	return out
}

// applyJobConfig materializes the problem's judge configuration into the
// wire config, uploading or reusing assets as needed.
func applyJobConfig(ctx context.Context, m *materializer, job *Job, config problem.JudgeConfig) error {
	if (job.ProblemType == "interactive" || job.ProblemType == "communication") && config.ScoreMax > 0 {
		job.Config.Judge = &JudgeOptions{ScoreMax: config.ScoreMax}
	}
	if (job.ProblemType == "traditional" && !job.RunOnly) || job.ProblemType == "output_only" || job.ProblemType == "interactive" && config.Checker != nil {
		checker := &CheckerConfig{Kind: "default"}
		if config.Checker != nil && config.Checker.Kind != "" {
			checker.Kind = config.Checker.Kind
		}
		if checker.Kind == "testlib" {
			id, err := m.judgeAsset(ctx, *config.Checker.Source, "checker", "text/x-c++src")
			if err != nil {
				return err
			}
			checker.Source = &FileRef{FileID: id}
		}
		job.Config.Checker = checker
	}
	switch job.ProblemType {
	case "interactive", "communication":
		interactorID, err := m.judgeAsset(ctx, *config.Interactor, "interactor", "text/x-c++src")
		if err != nil {
			return err
		}
		job.Config.Interactor = &FileRef{FileID: interactorID}
		if config.Communication != nil {
			communication := &CommunicationConfig{Mode: config.Communication.Mode}
			if config.Communication.Mode == "single_source" && config.Communication.Harness != nil {
				harnessID, err := m.judgeAsset(ctx, *config.Communication.Harness, "harness", "text/x-c++src")
				if err != nil {
					return err
				}
				communication.Harness = &FileRef{FileID: harnessID}
			}
			job.Config.Communication = communication
		}
	}
	for _, header := range config.Headers {
		id, err := m.judgeAsset(ctx, header.Source, "header", "text/plain; charset=utf-8")
		if err != nil {
			return err
		}
		job.Config.Headers = append(job.Config.Headers, HeaderFile{Name: header.Name, FileID: id})
	}
	if config.Wrap != nil {
		wrap := &WrapConfig{}
		if config.Wrap.Prepend != nil {
			id, err := m.judgeAsset(ctx, *config.Wrap.Prepend, "wrap", "text/plain; charset=utf-8")
			if err != nil {
				return err
			}
			wrap.Prepend = &FileRef{FileID: id}
		}
		if config.Wrap.Append != nil {
			id, err := m.judgeAsset(ctx, *config.Wrap.Append, "wrap", "text/plain; charset=utf-8")
			if err != nil {
				return err
			}
			wrap.Append = &FileRef{FileID: id}
		}
		job.Config.Wrap = wrap
	}
	if config.FileIO != nil {
		job.Config.FileIO = &FileIOConfig{Input: config.FileIO.Input, Output: config.FileIO.Output}
	}
	return nil
}

// WaitSample polls for one IDE sample-run result.  The results consumer
// stores results by job id; sample jobs are registered on demand.
func (s *Service) WaitSample(ctx context.Context, jobID string) (JobResult, error) {
	id, err := uuid.Parse(jobID)
	if err != nil {
		return JobResult{}, ErrInvalidSubmission
	}
	for {
		var result JobResult
		var ok bool
		if s.db != nil {
			var raw []byte
			err := s.db.QueryRowContext(ctx, `SELECT data FROM judge.sample_results WHERE id=$1`, id.String()).Scan(&raw)
			if err == nil {
				if err = json.Unmarshal(raw, &result); err != nil {
					return JobResult{}, err
				}
				ok = true
			} else if err != sql.ErrNoRows {
				return JobResult{}, err
			}
		} else {
			s.mu.RLock()
			result, ok = s.sampleResults[id]
			s.mu.RUnlock()
		}
		if ok {
			return result, nil
		}
		if ctx.Err() != nil {
			return JobResult{}, ErrJudgeUnavailable
		}
		select {
		case <-ctx.Done():
			return JobResult{}, ErrJudgeUnavailable
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// StoreSampleResult is wired from the results consumer for sample jobs
// (before ApplyResult's submission lookup rejects the unknown submission).
func (s *Service) StoreSampleResult(result JobResult) error {
	return s.StoreSampleResultContext(context.Background(), result)
}

func (s *Service) StoreSampleResultContext(ctx context.Context, result JobResult) error {
	stored, err := s.sampleResultAlreadyStored(ctx, result)
	if err != nil {
		return err
	}
	if stored {
		return nil
	}
	records, err := s.prepareSampleResultArtifacts(ctx, result)
	if err != nil {
		return err
	}
	if s.db != nil {
		return s.storeSQLSampleResult(ctx, result, records)
	}
	if id, err := uuid.Parse(result.JobID); err == nil {
		s.mu.Lock()
		if s.sampleResults == nil {
			s.sampleResults = map[uuid.UUID]JobResult{}
		}
		s.sampleResults[id] = result
		s.mu.Unlock()
	}
	return nil
}

func (s *Service) sampleResultAlreadyStored(ctx context.Context, result JobResult) (bool, error) {
	if s.db != nil {
		var runID string
		err := s.db.QueryRowContext(ctx, `SELECT data->>'run_id' FROM judge.sample_results WHERE id=$1 AND deleted_at IS NULL`, result.JobID).Scan(&runID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return runID == result.RunID, nil
	}
	id, err := uuid.Parse(result.JobID)
	if err != nil {
		return false, nil
	}
	s.mu.RLock()
	prior, exists := s.sampleResults[id]
	s.mu.RUnlock()
	return exists && prior.RunID == result.RunID, nil
}

func (s *Service) prepareSampleResultArtifacts(ctx context.Context, result JobResult) ([]StoredObject, error) {
	var queued queuedJob
	if s.db != nil {
		var raw []byte
		if err := s.db.QueryRowContext(ctx, `SELECT data FROM judge.outbox WHERE id=$1 AND deleted_at IS NULL`, result.JobID).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrSubmissionNotFound
			}
			return nil, err
		}
		if err := json.Unmarshal(raw, &queued); err != nil {
			return nil, err
		}
	} else {
		id, err := uuid.Parse(result.JobID)
		if err != nil {
			return nil, ErrInvalidSubmission
		}
		s.mu.RLock()
		queued = s.sampleJobs[id]
		s.mu.RUnlock()
		if queued.Job.JobID == "" {
			return nil, ErrSubmissionNotFound
		}
	}
	if !queued.Sample {
		return nil, ErrSubmissionNotFound
	}
	if queued.Job.RunID != result.RunID || queued.Job.Attempt != result.Attempt || !validJobResult(result, testCaseIDs(queued.Job.Tests)) || !validArtifactKinds(queued.Job, result) {
		return nil, fmt.Errorf("%w: sample result identity mismatch", ErrInvalidArtifactReference)
	}
	tasks := sampleArtifactTasks(result, queued.Job.Limits.OutputBytes)
	if len(tasks) == 0 {
		return nil, nil
	}
	owner, slug := queued.SampleOwner, queued.SampleSlug
	if owner == uuid.Nil {
		return nil, fmt.Errorf("%w: sample owner metadata is missing", ErrInvalidArtifactReference)
	}
	if s.artifactStore == nil {
		return nil, ErrJudgeUnavailable
	}
	seen := map[string]struct{}{}
	records := make([]StoredObject, 0, len(tasks))
	for _, task := range tasks {
		if task.ref.Bytes < 0 || task.ref.Bytes > task.limit || !sha256Pattern.MatchString(task.ref.SHA256) {
			return nil, fmt.Errorf("%w: invalid sample %s metadata", ErrInvalidArtifactReference, task.scope.Kind)
		}
		id, err := uuid.Parse(task.ref.ID)
		if err != nil || id.String() != strings.ToLower(task.ref.ID) {
			return nil, fmt.Errorf("%w: invalid sample artifact id", ErrInvalidArtifactReference)
		}
		if _, ok := seen[task.ref.ID]; ok {
			return nil, fmt.Errorf("%w: duplicate sample artifact id", ErrInvalidArtifactReference)
		}
		seen[task.ref.ID] = struct{}{}
		record, err := s.artifactStore.PrepareJudgeArtifact(ctx, task.ref.ID, owner, slug, task.ref.Bytes, task.scope)
		if err != nil {
			return nil, err
		}
		if record.ID != task.ref.ID || record.Bytes != task.ref.Bytes || record.SHA256 != task.ref.SHA256 {
			return nil, fmt.Errorf("%w: sample artifact metadata mismatch", ErrInvalidArtifactReference)
		}
		records = append(records, record)
	}
	return records, nil
}

type sampleArtifactTask struct {
	ref   *ArtifactRef
	scope JudgeArtifactScope
	limit int64
}

func sampleArtifactTasks(result JobResult, outputLimit int64) []sampleArtifactTask {
	if outputLimit <= 0 || outputLimit > 512<<20 {
		outputLimit = 512 << 20
	}
	var tasks []sampleArtifactTask
	if result.CompileFile != nil {
		tasks = append(tasks, sampleArtifactTask{result.CompileFile, JudgeArtifactScope{JobID: result.JobID, RunID: result.RunID, Attempt: result.Attempt, Kind: "compileOutput", SHA256: result.CompileFile.SHA256}, 64 << 20})
	}
	for _, item := range result.CaseResults {
		for _, ref := range []struct {
			file  *ArtifactRef
			kind  string
			limit int64
		}{
			{item.OutputFile, "output", outputLimit}, {item.FeedFile, "feed", outputLimit}, {item.StageAOutputFile, "stageAOutput", outputLimit},
			{item.StderrFile, "stderr", 512 << 20}, {item.CheckerOutputFile, "checkerOutput", 512 << 20},
		} {
			if ref.file != nil {
				tasks = append(tasks, sampleArtifactTask{ref.file, JudgeArtifactScope{JobID: result.JobID, RunID: result.RunID, Attempt: result.Attempt, CaseID: item.CaseID, Kind: ref.kind, SHA256: ref.file.SHA256}, ref.limit})
			}
		}
	}
	return tasks
}

// ReadSampleArtifact returns a bounded object body for an online IDE result.
// An absent kind is an empty successful result, as with a clean compile.
func (s *Service) ReadSampleArtifact(ctx context.Context, actor uuid.UUID, slug, jobID, kind string) ([]byte, error) {
	result, err := s.WaitSample(ctx, jobID)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "output", "stderr", "feed", "stageAOutput", "checkerOutput", "compileOutput":
	default:
		return nil, ErrInvalidSubmission
	}
	var ref *ArtifactRef
	var caseID string
	if kind == "compileOutput" {
		ref = result.CompileFile
	} else if len(result.CaseResults) > 0 {
		c := result.CaseResults[0]
		caseID = c.CaseID
		switch kind {
		case "output":
			ref = c.OutputFile
		case "stderr":
			ref = c.StderrFile
		case "feed":
			ref = c.FeedFile
		case "stageAOutput":
			ref = c.StageAOutputFile
		case "checkerOutput":
			ref = c.CheckerOutputFile
		}
	}
	var queued queuedJob
	if s.db != nil {
		var raw []byte
		if err := s.db.QueryRowContext(ctx, `SELECT data FROM judge.outbox WHERE id=$1 AND deleted_at IS NULL`, jobID).Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &queued); err != nil {
			return nil, err
		}
	} else {
		id, err := uuid.Parse(jobID)
		if err != nil {
			return nil, ErrInvalidSubmission
		}
		s.mu.RLock()
		queued = s.sampleJobs[id]
		s.mu.RUnlock()
	}
	if !queued.Sample || queued.Job.RunID != result.RunID || queued.Job.Attempt != result.Attempt {
		return nil, ErrInvalidSubmission
	}
	owner, storedSlug := queued.SampleOwner, queued.SampleSlug
	if owner == uuid.Nil {
		return nil, ErrInvalidSubmission
	}
	if owner != actor || strings.ToLower(strings.TrimSpace(slug)) != storedSlug {
		return nil, ErrSubmissionForbidden
	}
	if ref == nil {
		return []byte{}, nil
	}
	reader, ok := s.artifactStore.(JudgeArtifactReader)
	if !ok {
		return nil, ErrJudgeUnavailable
	}
	limit := int64(1 << 20)
	if kind == "compileOutput" {
		limit = 16 << 10
	} else if kind == "output" || kind == "feed" || kind == "stageAOutput" {
		limit = queued.Job.Limits.OutputBytes
	}
	if kind == "output" || kind == "feed" || kind == "stageAOutput" {
		if limit <= 0 || limit > 1<<20 {
			limit = 1 << 20
		}
	} else if limit <= 0 || limit > 1<<20 {
		limit = 1 << 20
	}
	return reader.ReadJudgeArtifact(ctx, ref.ID, owner, storedSlug, JudgeArtifactScope{JobID: jobID, RunID: result.RunID, Attempt: result.Attempt, CaseID: caseID, Kind: kind, SHA256: ref.SHA256}, limit)
}

// FormatTopCoderValue renders stdout in TopCoder's brace notation when it
// parses as a flat token list (one value per line, or whitespace/JSON-array
// separated); unparseable output is returned verbatim.
func FormatTopCoderValue(stdout string) string {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return ""
	}
	// Already brace-shaped or multi-token with braces: keep verbatim.
	if strings.HasPrefix(trimmed, "{") {
		return trimmed
	}
	tokens := strings.Fields(trimmed)
	if len(tokens) <= 1 {
		return trimmed
	}
	// All-token list like "1 2 3" or newline-separated values.
	allAtomic := true
	for _, token := range tokens {
		if strings.ContainsAny(token, `"{}()'`) {
			allAtomic = false
			break
		}
	}
	if allAtomic {
		return "{" + strings.Join(tokens, ",") + "}"
	}
	return trimmed
}

// assetPresent mirrors problem.Asset authoring: either inline text or an
// uploaded file id.
func assetPresent(asset problem.Asset) bool {
	return asset.Text != "" || asset.FileID != uuid.Nil
}

// SampleRunRequest is one online-IDE run: user source plus the sample
// inputs of one problem (the caller materializes them).
type SampleRunRequest struct {
	Actor          uuid.UUID
	ProblemSlug    string
	Language       string
	Source         string
	SampleInput    string
	ExpectedOutput *string
}

// RunSample builds a single-test job for the online IDE and publishes it.
// Returns the job identity the caller waits on; the result flows through
// the normal results stream, and SampleResultOf extracts stdout/stderr.
func (s *Service) RunSample(ctx context.Context, req SampleRunRequest, publish JobPublisher) (jobID, runID string, err error) {
	if s.db != nil {
		err = s.runDatabase("__new__", req.Actor, true, "RunSample", "", func(rows *Service) error {
			var err error
			jobID, runID, err = rows.RunSample(ctx, req, func(_ context.Context, job Job) error {
				rows.pendingJobs = append(rows.pendingJobs, queuedJob{Job: job, Sample: true, SampleOwner: req.Actor, SampleSlug: req.ProblemSlug})
				return nil
			})
			return err
		})
		return
	}

	req.ProblemSlug = strings.ToLower(strings.TrimSpace(req.ProblemSlug))
	if req.Actor == uuid.Nil || req.ProblemSlug == "" || len(req.Source) == 0 || len(req.Source) > 1024*1024 {
		return "", "", ErrInvalidSubmission
	}
	language := strings.ToLower(strings.TrimSpace(req.Language))
	if !validSubmissionLanguage(language) {
		return "", "", ErrInvalidSubmission
	}
	detail, err := s.problems.Problem(req.Actor, req.ProblemSlug)
	if err != nil {
		return "", "", ErrSubmissionForbidden
	}
	if published, ok := problem.PublishedDetail(detail); ok {
		detail = published
	}
	if _, allowed := problem.FindProblemLanguage(detail.Languages, language); !allowed {
		return "", "", ErrUnsupportedLanguage
	}
	if req.ExpectedOutput != nil && detail.CurrentRevision.TypeCode != "traditional" {
		return "", "", ErrInvalidSubmission
	}
	objects, storage, err := s.objectPipeline()
	if err != nil {
		return "", "", err
	}
	caseID := "ide-sample-" + uuid.NewString()[:8]
	job := Job{
		JobID: uuid.NewString(), SubmissionID: uuid.NewString(),
		RunID: uuid.NewString(), Attempt: 1, ProblemID: detail.ID.String(),
		ProblemType:     detail.CurrentRevision.TypeCode,
		Language:        language,
		LanguageVersion: problem.WireLanguageVersion(language),
		Storage:         storage,
		Limits: Limits{
			CPUMs: int64(detail.CurrentRevision.TimeLimitMS), WallMs: int64(detail.CurrentRevision.TimeLimitMS * 2),
			MemoryBytes: int64(detail.CurrentRevision.MemoryLimitKB) * 1024, OutputBytes: 1024 * 1024,
			Processes: 64,
		},
	}
	job.Tests = []Test{{CaseID: caseID}}
	if job.ProblemType == "traditional" && req.ExpectedOutput == nil {
		job.RunOnly = true
	}
	_, sampleOptions := resolveLanguageOptions(detail.Languages, language)
	// The worker language table is keyed by bare slug ("cpp"); the user-facing
	// reference ("cpp/11") must be wired down before Validate.
	wireLanguage, ok := WireLanguage(language)
	if !ok {
		return "", "", ErrInvalidSubmission
	}
	job.Language = wireLanguage
	job.LanguageOptions = sampleOptions
	m := newMaterializer(objects, req.Actor, req.ProblemSlug)
	mainID, err := m.text(ctx, req.Source, "source", "text/plain; charset=utf-8")
	if err != nil {
		return "", "", err
	}
	job.Sources = append(job.Sources, Source{Role: SourceRoleMain, FileID: mainID})
	inputID, err := m.text(ctx, req.SampleInput, "input", "text/plain; charset=utf-8")
	if err != nil {
		return "", "", err
	}
	job.Tests[0].Input = inputID
	if job.ProblemType == "traditional" && req.ExpectedOutput != nil {
		answerID, err := m.text(ctx, *req.ExpectedOutput, "answer", "text/plain; charset=utf-8")
		if err != nil {
			return "", "", err
		}
		job.Tests[0].Answer = answerID
	}
	if detail.CurrentRevision.TypeConfig != nil {
		judgeConfig, err := problem.ParseJudgeConfig(detail.CurrentRevision.TypeConfig)
		if err == nil {
			if err := applyJobConfig(ctx, m, &job, judgeConfig); err != nil {
				return "", "", err
			}
		}
	}
	job.Files = m.entries
	if err := job.Validate(); err != nil {
		return "", "", err
	}
	if publish == nil {
		return "", "", ErrJudgeUnavailable
	}
	if err := publish(ctx, job); err != nil {
		return "", "", ErrJudgeUnavailable
	}
	s.mu.Lock()
	s.sampleJobs[uuid.MustParse(job.JobID)] = queuedJob{Job: job, Sample: true, SampleOwner: req.Actor, SampleSlug: req.ProblemSlug}
	s.mu.Unlock()
	return job.JobID, job.RunID, nil
}

func countCases(testdata problem.TestDataRevision) int {
	count := 0
	for _, group := range testdata.Groups {
		count += len(group.Cases)
	}
	return count
}

func submissionFingerprint(input SubmissionInput, isOpen bool) string {
	sum := sha256.New()
	_, _ = sum.Write([]byte(input.Actor.String()))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(input.TeamID.String()))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(input.ContestID.String()))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(input.VirtualParticipationID.String()))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(input.ProblemSlug))
	if input.Temporary != nil {
		_, _ = sum.Write([]byte(input.Temporary.fingerprint))
	}
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(input.Language))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(fmt.Sprintf("%d:%d", len(input.SourceText), len(input.IdempotencyKey))))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(input.SourceText))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(answerDigest(input.Answers)))
	_, _ = sum.Write([]byte(input.PartnerSourceText))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(fmt.Sprintf("%t", isOpen)))
	_, _ = sum.Write([]byte(fmt.Sprintf(":%t", input.Public != nil && *input.Public)))
	return hex.EncodeToString(sum.Sum(nil))
}

// resolveLanguageOptions finds the pinned compile options for a stored
// language ref ("cpp/11", "go", etc.).
func resolveLanguageOptions(languages []problem.ProblemLanguage, stored string) (problem.ProblemLanguage, string) {
	entry, ok := problem.FindProblemLanguage(languages, stored)
	if !ok {
		return problem.ProblemLanguage{}, ""
	}
	return entry, entry.Options
}

// validSubmissionLanguage accepts registered language/version refs;
// per-problem allow-lists gate further in Create and RunSample.
func validSubmissionLanguage(language string) bool {
	return problem.ValidLanguageRef(language)
}

func validRevisionReason(reason string) bool {
	return len(strings.TrimSpace(reason)) <= 2048
}

func statusFromVerdict(verdict string) SubmissionStatus {
	switch normalizeVerdict(verdict) {
	case "accepted", "wrong_answer", "time_limit", "memory_limit", "output_limit_exceeded", "runtime_error", "compile_error", "uke", "unknown_error":
		return SubmissionStatusDone
	case "system_error":
		return SubmissionStatusFailed
	default:
		return SubmissionStatusRunning
	}
}

func normalizeVerdict(verdict string) string {
	return strings.ToLower(strings.TrimSpace(verdict))
}

// caseRecordsFromResultLocked converts the worker report into stored case
// records under the service lock.  Worker case scores are percentages; with
// a scoring snapshot they are converted into points of the case's share of
// the full score, annotated with the subtask group and materialized
// artifacts (per problem type).
func (s *Service) caseRecordsFromResultLocked(submissionID uuid.UUID, snapshot *scoreSnapshot, results []CaseResult) []CaseRecord {
	if results == nil {
		return nil
	}
	out := make([]CaseRecord, 0, len(results))
	for _, result := range results {
		checkerMessage := result.CheckerMessage
		code := VerdictCode(result.Verdict)
		if code == "compile_error" || code == "system_error" || code == "uke" {
			checkerMessage = ""
		}
		status := statusFromVerdict(result.Verdict)
		if code == "skipped" {
			status = SubmissionStatusDone
		}
		record := CaseRecord{
			CaseID: result.CaseID, CaseNo: result.CaseNo,
			Status:  string(status),
			Verdict: normalizeVerdict(result.Verdict), VerdictCode: code,
			Score:  result.Score,
			TimeMS: result.TimeMS, WallTimeMS: result.WallTimeMS, MemoryKB: result.PeakMemoryKB,
			StageATimeMS: result.StageATimeMS, StageBTimeMS: result.StageBTimeMS,
			ExitCode: result.ExitCode, Message: result.Message, CheckerMessage: checkerMessage, Sandbox: result.Sandbox,
		}
		if snapshot != nil {
			if meta, ok := snapshot.Cases[result.CaseID]; ok {
				points := meta.MaxScore * result.Score / 100
				record.Score = points
				record.MaxScore = &meta.MaxScore
				record.GroupName = meta.GroupName
				record.GroupOrdinal = meta.GroupOrdinal
			}
			record.Artifacts = s.materializeArtifactsLocked(submissionID, snapshot, result)
		}
		out = append(out, record)
	}
	return out
}

func validJobResult(result JobResult, expectedCaseIDs []string) bool {
	if _, err := uuid.Parse(result.JobID); err != nil || result.RunID == "" {
		return false
	}
	if _, err := uuid.Parse(result.RunID); err != nil || result.Attempt < 1 {
		return false
	}
	if len(result.Message) > 4096 {
		return false
	}
	if !validVerdict(result.Verdict) || result.Score < 0 || result.Score > 100 ||
		result.TotalTimeMS < 0 || result.PeakMemoryKB < 0 {
		return false
	}
	if VerdictCode(result.Verdict) == "uke" {
		return result.CaseCount == 0 && len(result.CaseResults) == 0 && result.Score == 0 && result.TotalTimeMS == 0 && result.PeakMemoryKB == 0 && result.Message != ""
	}
	// Admin termination is the sole zero-case system_error result accepted.
	// Keep this exact so ordinary worker reports cannot bypass case validation.
	if isAdminTerminationResult(result) {
		return result.CaseCount == 0 && len(result.CaseResults) == 0 && result.Score == 0 && result.TotalTimeMS == 0 && result.PeakMemoryKB == 0 && result.CompileFile == nil && result.Compiler == "" && result.Isolate == "" && result.Sandbox == "" && result.StartedAt != nil && result.FinishedAt != nil
	}
	if result.CaseCount < 1 || len(result.CaseResults) != result.CaseCount ||
		len(expectedCaseIDs) != len(result.CaseResults) {
		return false
	}
	for i, item := range result.CaseResults {
		if item.JobID != result.JobID || item.RunID != result.RunID ||
			item.CaseNo != i+1 || item.CaseID != expectedCaseIDs[i] ||
			!validVerdict(item.Verdict) ||
			item.Score < 0 || item.Score > 100 || item.TimeMS < 0 ||
			item.WallTimeMS < 0 || item.PeakMemoryKB < 0 || item.OutputBytes < 0 || !validStageTimes(item.TimeMS, item.StageATimeMS, item.StageBTimeMS) {
			return false
		}
		if len(item.CheckerMessage) > 4096 || len(item.Message) > 4096 || len(item.Sandbox) > 128 {
			return false
		}
	}
	return true
}

func isAdminTerminationResult(result JobResult) bool {
	return normalizeVerdict(result.Verdict) == "system_error" && result.Message == AdminTerminationMessage && result.CaseCount == 0 && len(result.CaseResults) == 0
}

func validVerdict(verdict string) bool {
	switch normalizeVerdict(verdict) {
	case "accepted", "wrong_answer", "time_limit", "memory_limit", "output_limit_exceeded",
		"runtime_error", "compile_error", "system_error", "uke", "unknown_error", "skipped":
		return true
	default:
		return false
	}
}

func testCaseIDs(tests []Test) []string {
	ids := make([]string, len(tests))
	for i := range tests {
		ids[i] = tests[i].CaseID
	}
	return ids
}

func (s *Service) codePermission(actor uuid.UUID, stored *StoredSubmission, canSee bool) string {
	if stored.Sharing.IsPublic && stored.Sharing.IsOpenSource && canSee {
		return "open"
	}
	if canSee {
		if actor == stored.UserID {
			return "owner"
		}
		if s.identities.IsAdmin(actor) {
			return "admin"
		}
		return "admin"
	}
	return "denied"
}

func (s *Service) publish(id uuid.UUID, event LiveEvent) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sub := range s.subscribers[id] {
		select {
		case sub.out <- event:
		default:
		}
	}
}

func scopedIdempotencyKey(actor uuid.UUID, key string) string {
	if strings.TrimSpace(key) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(actor.String() + ":" + key))
	return hex.EncodeToString(sum[:])
}
