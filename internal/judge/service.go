package judge

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

var (
	ErrSubmissionNotFound  = errors.New("submission not found")
	ErrSubmissionForbidden = errors.New("submission permission denied")
	ErrInvalidSubmission   = errors.New("invalid submission")
	ErrJudgeUnavailable    = errors.New("judge is unavailable")
)

type ProblemStore interface {
	Problem(actor uuid.UUID, slug string) (problem.ProblemDetail, error)
	LatestPublishedTestData(actor uuid.UUID, slug string) (problem.TestDataRevision, error)
	TestDataRevision(actor uuid.UUID, slug, id string) (problem.TestDataRevision, error)
	Can(actor uuid.UUID, slug string, permission problem.Permission) bool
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
	Actor          uuid.UUID
	TeamID         uuid.UUID
	ProblemSlug    string
	Language       string
	SourceText     string
	DefaultOpen    bool
	OpenSource     *bool
	Reason         string
	IdempotencyKey string
	ContestID      uuid.UUID
}

type Transfer struct {
	Kind     string         `json:"kind"`
	RootPath string         `json:"rootPath"`
	Config   map[string]any `json:"config,omitempty"`
}

type SubmissionRevision struct {
	ID                 uuid.UUID        `json:"id"`
	RevisionNo         int              `json:"revisionNo"`
	Trigger            string           `json:"trigger"`
	JobID              uuid.UUID        `json:"jobId"`
	RunID              string           `json:"runId"`
	ProblemRevisionID  uuid.UUID        `json:"problemRevisionId"`
	TestdataRevisionID uuid.UUID        `json:"testdataRevisionId"`
	SourceSHA256       string           `json:"sourceSha256"`
	IsOpenSource       bool             `json:"isOpenSource"`
	RequestedBy        uuid.UUID        `json:"requestedBy"`
	Reason             string           `json:"reason,omitempty"`
	Status             SubmissionStatus `json:"status"`
	Verdict            string           `json:"verdict"`
	VerdictCode        string           `json:"verdictCode,omitempty"`
	Score              float64          `json:"score"`
	MaxScore           *float64         `json:"maxScore,omitempty"`
	SubtaskResults     []SubtaskResult  `json:"subtaskResults,omitempty"`
	CompileOutput      *Artifact        `json:"compileOutput,omitempty"`
	TotalTimeMS        int64            `json:"totalTimeMs"`
	PeakMemoryKB       int64            `json:"peakMemoryKb"`
	CaseResults        []CaseRecord     `json:"cases"`
	ExpectedCaseIDs    []string         `json:"-"`
	scoreMeta          *scoreSnapshot   `json:"-"`
	CreatedAt          time.Time        `json:"createdAt"`
	FinishedAt         *time.Time       `json:"finishedAt,omitempty"`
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
	TimeMS         int64      `json:"timeMs"`
	WallTimeMS     int64      `json:"wallTimeMs"`
	MemoryKB       int64      `json:"memoryKb"`
	ExitCode       int        `json:"exitCode"`
	CheckerMessage string     `json:"checkerMessage,omitempty"`
	Sandbox        string     `json:"sandbox,omitempty"`
	Artifacts      *Artifacts `json:"artifacts,omitempty"`
}

type Submission struct {
	ID                uuid.UUID `json:"id"`
	UserID            uuid.UUID `json:"userId"`
	TeamID            uuid.UUID `json:"teamId,omitempty"`
	ContestID         uuid.UUID `json:"contestId,omitempty"`
	ProblemID         uuid.UUID `json:"problemId"`
	ProblemSlug       string    `json:"problemSlug"`
	ProblemTitle      string    `json:"problemTitle,omitempty"`
	Language          string    `json:"language"`
	CurrentRevisionID uuid.UUID `json:"currentRevisionId"`
	CreatedAt         time.Time `json:"createdAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
}

type SubmissionView struct {
	Submission
	Source          *string              `json:"source,omitempty"`
	SourceAvailable bool                 `json:"sourceAvailable"`
	CodePermission  string               `json:"codePermission"`
	CurrentRevision SubmissionRevision   `json:"currentRevision"`
	Revisions       []SubmissionRevision `json:"revisions"`
}

type StoredSubmission struct {
	Submission
	source    string
	transfer  Transfer
	revisions []SubmissionRevision
	jobs      map[uuid.UUID]uuid.UUID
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
	mu sync.RWMutex

	problems          ProblemStore
	identities        IdentityStore
	items             map[uuid.UUID]*StoredSubmission
	byJob             map[uuid.UUID]uuid.UUID
	artifacts         map[uuid.UUID]storedArtifact
	objects           ObjectStore
	contestVisibility ContestVisibilitySource
	teamAccess        TeamAccessSource
	subscribers       map[uuid.UUID]map[int64]subscriber
	idempotency       map[string]idempotencyRecord
	nextSubID         int64
}

func NewService(problems ProblemStore, identities IdentityStore) *Service {
	return &Service{
		problems: problems, identities: identities,
		items: map[uuid.UUID]*StoredSubmission{}, byJob: map[uuid.UUID]uuid.UUID{},
		artifacts:   map[uuid.UUID]storedArtifact{},
		subscribers: map[uuid.UUID]map[int64]subscriber{},
		idempotency: map[string]idempotencyRecord{},
	}
}

type JobPublisher func(context.Context, Job) error

func (s *Service) Create(ctx context.Context, input SubmissionInput, publish JobPublisher) (SubmissionView, error) {
	input.ProblemSlug = strings.ToLower(strings.TrimSpace(input.ProblemSlug))
	input.Language = strings.ToLower(strings.TrimSpace(input.Language))
	if input.Actor == uuid.Nil || input.ProblemSlug == "" || !validSubmissionLanguage(input.Language) ||
		len(input.SourceText) == 0 || len(input.SourceText) > 1024*1024 || !validRevisionReason(input.Reason) {
		return SubmissionView{}, ErrInvalidSubmission
	}
	if s.problems == nil || s.identities == nil {
		return SubmissionView{}, ErrJudgeUnavailable
	}
	if input.TeamID != uuid.Nil && !s.identities.IsTeamMember(input.TeamID, input.Actor) {
		return SubmissionView{}, ErrSubmissionForbidden
	}
	detail, err := s.problems.Problem(input.Actor, input.ProblemSlug)
	if err != nil {
		return SubmissionView{}, ErrSubmissionForbidden
	}
	if detail.DeletedAt != nil || detail.CurrentRevision.PublishedAt == nil || detail.CurrentRevision.State != problem.StateActive {
		return SubmissionView{}, ErrInvalidSubmission
	}
	testdata, err := s.problems.LatestPublishedTestData(input.Actor, input.ProblemSlug)
	if err != nil || testdata.PublishedAt == nil || countCases(testdata) == 0 {
		return SubmissionView{}, ErrInvalidSubmission
	}
	testdata, err = s.resolveTestData(ctx, input.ProblemSlug, testdata)
	if err != nil {
		return SubmissionView{}, err
	}
	isOpen := input.DefaultOpen
	if input.OpenSource != nil {
		isOpen = *input.OpenSource
	}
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
	id := uuid.New()
	jobID := uuid.New()
	sourceSum := sha256.Sum256([]byte(input.SourceText))
	revision := SubmissionRevision{
		ID: uuid.New(), RevisionNo: 1, Trigger: "submit", JobID: jobID,
		ProblemRevisionID: detail.CurrentRevision.ID, TestdataRevisionID: testdata.ID,
		SourceSHA256: hex.EncodeToString(sourceSum[:]), IsOpenSource: isOpen,
		RequestedBy: input.Actor, Reason: strings.TrimSpace(input.Reason),
		Status: SubmissionStatusQueued, Verdict: "queued", CreatedAt: now,
	}
	stored := &StoredSubmission{
		Submission: Submission{
			ID: id, UserID: input.Actor, TeamID: input.TeamID, ContestID: input.ContestID, ProblemID: detail.ID,
			ProblemSlug: detail.Slug, ProblemTitle: problemTitle(detail), Language: input.Language,
			CurrentRevisionID: revision.ID,
			CreatedAt:         now, UpdatedAt: now,
		},
		source: input.SourceText, revisions: []SubmissionRevision{revision}, jobs: map[uuid.UUID]uuid.UUID{jobID: id},
	}
	job, transfer, err := buildTempJob(stored, detail.CurrentRevision, testdata, revision, input.SourceText)
	if err != nil {
		_ = os.RemoveAll(transfer.RootPath)
		return SubmissionView{}, err
	}
	revision.RunID = job.RunID
	revision.ExpectedCaseIDs = testCaseIDs(job.Tests)
	revision.scoreMeta = buildScoreSnapshot(detail.CurrentRevision.TypeCode, testdata)
	revision.VerdictCode = VerdictCode(revision.Verdict)
	stored.revisions = []SubmissionRevision{revision}
	stored.transfer = transfer
	if publish != nil {
		if err := publish(ctx, job); err != nil {
			_ = os.RemoveAll(transfer.RootPath)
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

func (s *Service) List(actor uuid.UUID) []SubmissionView {
	items, _, _ := s.ListPage(actor, SubmissionQuery{})
	return items
}

// SubmissionQuery filters the submission listing.  Scope "mine"/"" keeps the
// historical behaviour (everything visible to the caller); "public" is the
// plaza: submissions on publicly visible root-domain problems plus contest
// submissions whose contest is globally visible with a live scoreboard and
// public own scores.
type SubmissionQuery struct {
	Scope       string // "" | mine | public
	ProblemSlug string
	ContestID   uuid.UUID
	TeamID      uuid.UUID
	Limit       int
	Cursor      string
}

// ContestVisibilitySource tells the judge service which contests feed the
// public plaza; *domain.Service implements it.
type ContestVisibilitySource interface {
	ContestPubliclyVisible(contestID uuid.UUID) bool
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	if query.Scope == "team" {
		if query.TeamID == uuid.Nil {
			return nil, "", ErrInvalidSubmission
		}
		if s.teamAccess == nil || !s.teamAccess.MayViewTeamSubmissions(query.TeamID, actor) {
			return nil, "", ErrSubmissionForbidden
		}
	}
	items := make([]StoredSubmission, 0, len(s.items))
	for _, item := range s.items {
		items = append(items, *item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.After(items[j].CreatedAt) })

	offset := 0
	if query.Cursor != "" {
		decoded, err := base64.URLEncoding.DecodeString(query.Cursor)
		if err != nil {
			return nil, "", ErrInvalidSubmission
		}
		parsed, err := strconv.Atoi(strings.TrimPrefix(string(decoded), "o:"))
		if err != nil || parsed < 0 {
			return nil, "", ErrInvalidSubmission
		}
		offset = parsed
	}
	out := make([]SubmissionView, 0)
	next := ""
	for i := range items {
		if offset > 0 {
			offset--
			continue
		}
		if !s.matchesQueryLocked(actor, &items[i], query) {
			continue
		}
		if view, err := s.viewLocked(actor, &items[i]); err == nil {
			// Lists report whether source is readable but do not dump up to 1 MiB
			// of source for every open submission.
			view.Source = nil
			out = append(out, view)
			if query.Limit > 0 && len(out) >= query.Limit && i+1 < len(items) {
				next = base64.URLEncoding.EncodeToString([]byte(fmt.Sprintf("o:%d", i+1)))
				break
			}
		}
	}
	return out, next, nil
}

// matchesQueryLocked applies the listing filters before the regular
// per-viewer visibility check (which always runs in viewLocked).
func (s *Service) matchesQueryLocked(actor uuid.UUID, stored *StoredSubmission, query SubmissionQuery) bool {
	if query.ProblemSlug != "" && stored.ProblemSlug != strings.ToLower(strings.TrimSpace(query.ProblemSlug)) {
		return false
	}
	if query.ContestID != uuid.Nil && stored.ContestID != query.ContestID {
		return false
	}
	// Outside scope=team, teamId means "team-subject submissions"; the
	// team scope below defines its own richer semantics.
	if query.TeamID != uuid.Nil && query.Scope != "team" && stored.TeamID != query.TeamID {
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
	// Public plaza.  Contest submissions: only globally visible contests
	// with live scoreboards and public own scores.
	if stored.ContestID != uuid.Nil {
		return s.contestVisibility != nil && s.contestVisibility.ContestPubliclyVisible(stored.ContestID)
	}
	// Practice submissions: only publicly visible root-domain problems.
	// Problem() runs the caller's own visibility, so private problems drop
	// out here for everyone except their audience — which the plaza must
	// not leak either, hence the explicit public-visibility requirement.
	detail, err := s.problems.Problem(actor, stored.ProblemSlug)
	if err != nil {
		return false
	}
	if detail.DomainID != uuid.Nil {
		return false // team/personal-domain problem (zero UUID = root)
	}
	return detail.CurrentRevision.Visibility == problem.VisibilityPublic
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
}

// ContestSubmissions returns every submission linked to a contest in
// chronological order.  It backs the derived scoreboard; visibility
// filtering happens in the scoreboard layer, not here.
func (s *Service) ContestSubmissions(contestID uuid.UUID) []ContestSubmission {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]ContestSubmission, 0)
	for _, stored := range s.items {
		if stored.ContestID != contestID {
			continue
		}
		current := stored.currentRevision()
		items = append(items, ContestSubmission{
			ID: stored.ID, UserID: stored.UserID, ProblemSlug: stored.ProblemSlug,
			CreatedAt: stored.CreatedAt, Status: current.Status, Verdict: current.Verdict,
			Score: current.Score,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
	return items
}

func (s *Service) View(actor, id uuid.UUID) (SubmissionView, error) {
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
	if !validRevisionReason(reason) {
		return SubmissionView{}, ErrInvalidSubmission
	}
	s.mu.Lock()
	stored, ok := s.items[id]
	if !ok {
		s.mu.Unlock()
		return SubmissionView{}, ErrSubmissionNotFound
	}
	if !s.canManageProblem(actor, stored.ProblemSlug) && !s.isSubmissionSubject(actor, stored) && !s.identities.IsAdmin(actor) {
		s.mu.Unlock()
		return SubmissionView{}, ErrSubmissionForbidden
	}
	old := stored.currentRevision()
	testdata, err := s.problems.TestDataRevision(actor, stored.ProblemSlug, old.TestdataRevisionID.String())
	if err != nil {
		s.mu.Unlock()
		return SubmissionView{}, ErrInvalidSubmission
	}
	testdata, err = s.resolveTestData(ctx, stored.ProblemSlug, testdata)
	if err != nil {
		s.mu.Unlock()
		return SubmissionView{}, err
	}
	jobID := uuid.New()
	now := time.Now().UTC()
	revision := SubmissionRevision{
		ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Trigger: "rejudge", JobID: jobID,
		ProblemRevisionID: old.ProblemRevisionID, TestdataRevisionID: old.TestdataRevisionID,
		SourceSHA256: old.SourceSHA256, IsOpenSource: old.IsOpenSource,
		RequestedBy: actor, Reason: strings.TrimSpace(reason),
		Status: SubmissionStatusQueued, Verdict: "queued", CreatedAt: now,
	}
	problemRevision, ok := s.problemRevisionByID(actor, stored, old.ProblemRevisionID)
	if !ok {
		s.mu.Unlock()
		return SubmissionView{}, ErrInvalidSubmission
	}
	// A rejudge snapshots the scoring model afresh: historical revisions
	// keep the weights they were judged under.
	rejudgeSnapshot := buildScoreSnapshot(problemRevision.TypeCode, testdata)
	job, transfer, err := buildTempJob(stored, problemRevision, testdata, revision, stored.source)
	if err != nil {
		s.mu.Unlock()
		_ = os.RemoveAll(transfer.RootPath)
		return SubmissionView{}, err
	}
	revision.RunID = job.RunID
	revision.ExpectedCaseIDs = testCaseIDs(job.Tests)
	revision.scoreMeta = rejudgeSnapshot
	revision.VerdictCode = VerdictCode(revision.Verdict)
	if publish != nil {
		if err = publish(ctx, job); err != nil {
			s.mu.Unlock()
			_ = os.RemoveAll(transfer.RootPath)
			return SubmissionView{}, ErrJudgeUnavailable
		}
	}
	stored.revisions = append(stored.revisions, revision)
	stored.CurrentRevisionID = revision.ID
	stored.UpdatedAt = now
	stored.jobs[jobID] = stored.ID
	s.byJob[jobID] = stored.ID
	view, err := s.viewLocked(actor, stored)
	s.mu.Unlock()
	if err != nil {
		return SubmissionView{}, err
	}
	s.publish(id, LiveEvent{Type: "submission.rejudge_queued", Data: view})
	return view, nil
}

// ObjectStore is the private storage adapter used by the judge. Public file
// downloads use the storage category policy at the API boundary.
type ObjectStore interface {
	Put(ctx context.Context, owner uuid.UUID, problemSlug string, testdata bool, content, contentType string) (string, int64, error)
	Get(ctx context.Context, fileID string) (string, error)
	GetTestData(ctx context.Context, slug, fileID string) (string, error)
}

// SetObjectStore attaches the MinIO-backed storage service.
func (s *Service) SetObjectStore(objects ObjectStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects = objects
}

// ArtifactDownload is an internal legacy artifact reader. It is not used by
// HTTP download routes, which require storage ownership and download policies.
func (s *Service) ArtifactDownload(actor, fileID uuid.UUID) (string, error) {
	// The judge-side registry is the visibility anchor for every artifact:
	// object-store-backed ids are registered here too (with empty content),
	// so downloads always require the owning submission's visibility rules.
	s.mu.RLock()
	artifact, registryHit := s.artifacts[fileID]
	if !registryHit {
		s.mu.RUnlock()
		return "", ErrSubmissionNotFound
	}
	stored, ok := s.items[artifact.SubmissionID]
	if !ok {
		s.mu.RUnlock()
		return "", ErrSubmissionNotFound
	}
	allowed := s.canViewSubmission(actor, stored)
	s.mu.RUnlock()
	if !allowed {
		return "", ErrSubmissionForbidden
	}
	if artifact.Content != "" {
		return artifact.Content, nil
	}
	if s.objects != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if content, err := s.objects.Get(ctx, fileID.String()); err == nil {
			return content, nil
		}
	}
	return "", ErrSubmissionNotFound
}

func (s *Service) ApplyResult(result JobResult) error {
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
	ownerID := stored.UserID
	transferRoot := ""
	for i := range stored.revisions {
		if stored.revisions[i].JobID != jobID {
			continue
		}
		if !validJobResult(result, stored.revisions[i].ExpectedCaseIDs) {
			s.mu.Unlock()
			return ErrInvalidSubmission
		}
		now := time.Now().UTC()
		stored.revisions[i].Status = statusFromVerdict(result.Verdict)
		stored.revisions[i].Verdict = normalizeVerdict(result.Verdict)
		stored.revisions[i].VerdictCode = VerdictCode(result.Verdict)
		stored.revisions[i].Score = result.Score
		stored.revisions[i].TotalTimeMS = result.TotalTimeMS
		stored.revisions[i].PeakMemoryKB = result.PeakMemoryKB
		stored.revisions[i].CaseResults = s.caseRecordsFromResultLocked(stored.ID, stored.revisions[i].scoreMeta, result.CaseResults)
		if snapshot := stored.revisions[i].scoreMeta; snapshot != nil {
			total := snapshot.TotalMax
			stored.revisions[i].MaxScore = &total
			casePoints := map[string]float64{}
			caseVerdicts := map[string]string{}
			for _, record := range stored.revisions[i].CaseResults {
				casePoints[record.CaseID] = record.Score
				caseVerdicts[record.CaseID] = record.VerdictCode
			}
			stored.revisions[i].SubtaskResults = aggregateSubtasks(snapshot, casePoints, caseVerdicts)
		}
		if stored.revisions[i].VerdictCode == "compile_error" {
			// Preference order: the worker's dedicated compile_error log,
			// then its generic message, then the case-level report.
			compileLog := result.CompileError
			if compileLog == "" {
				compileLog = result.Message
			}
			if compileLog == "" && len(result.CaseResults) > 0 {
				compileLog = result.CaseResults[0].CheckerMessage
				if compileLog == "" {
					compileLog = result.CaseResults[0].Message
				}
			}
			stored.revisions[i].CompileOutput = s.storeArtifactLocked(stored.ID, compileLog)
		}
		stored.revisions[i].FinishedAt = &now
		stored.UpdatedAt = now
		transferRoot = filepath.Join("/tmp/problem", stored.ID.String(), fmt.Sprint(stored.revisions[i].RevisionNo))
		break
	}
	s.mu.Unlock()
	if transferRoot == "" {
		return ErrSubmissionNotFound
	}
	_ = os.RemoveAll(transferRoot)
	view, err := s.View(ownerID, id)
	if err != nil {
		return err
	}
	s.publish(id, LiveEvent{Type: "submission.updated", Data: view})
	return nil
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

func (s *Service) viewLocked(actor uuid.UUID, stored *StoredSubmission) (SubmissionView, error) {
	if !s.canViewSubmission(actor, stored) {
		return SubmissionView{}, ErrSubmissionForbidden
	}
	canSeeCode := s.canSeeCode(actor, stored)
	view := SubmissionView{
		Submission: stored.Submission, SourceAvailable: canSeeCode,
		CodePermission:  s.codePermission(actor, stored, canSeeCode),
		CurrentRevision: stored.currentRevision(),
		Revisions:       append([]SubmissionRevision(nil), stored.revisions...),
	}
	if canSeeCode {
		source := stored.source
		view.Source = &source
	}
	return view, nil
}

func (s *Service) canViewSubmission(actor uuid.UUID, stored *StoredSubmission) bool {
	if s.isSubmissionSubject(actor, stored) || s.identities.IsAdmin(actor) {
		return true
	}
	if _, err := s.problems.Problem(actor, stored.ProblemSlug); err != nil {
		return false
	}
	return stored.currentRevision().IsOpenSource || s.canManageProblem(actor, stored.ProblemSlug)
}

func (s *Service) canSeeCode(actor uuid.UUID, stored *StoredSubmission) bool {
	return stored.currentRevision().IsOpenSource || s.isSubmissionSubject(actor, stored) || s.identities.IsAdmin(actor)
}

func (s *Service) isSubmissionSubject(actor uuid.UUID, stored *StoredSubmission) bool {
	if actor == stored.UserID {
		return true
	}
	return stored.TeamID != uuid.Nil && s.identities.IsTeamMember(stored.TeamID, actor)
}

func (s *Service) canManageProblem(actor uuid.UUID, slug string) bool {
	return s.problems.Can(actor, slug, problem.PermissionEdit)
}

func (s *Service) problemRevisionByID(actor uuid.UUID, stored *StoredSubmission, id uuid.UUID) (problem.Revision, bool) {
	detail, err := s.problems.Problem(actor, stored.ProblemSlug)
	if err != nil {
		return problem.Revision{}, false
	}
	for _, revision := range detail.Revisions {
		if revision.ID == id {
			return revision, true
		}
	}
	return problem.Revision{}, false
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
	for _, locale := range detail.CurrentRevision.Locales {
		if locale.Title != "" {
			return locale.Title
		}
	}
	return ""
}

func buildTempJob(stored *StoredSubmission, problemRevision problem.Revision, testdata problem.TestDataRevision, revision SubmissionRevision, source string) (Job, Transfer, error) {
	root := filepath.Join(TempRootPrefix, stored.ID.String(), fmt.Sprint(revision.RevisionNo))
	if err := ensureTempRoot(root); err != nil {
		return Job{}, Transfer{}, err
	}
	transfer := Transfer{
		Kind: "temp_directory", RootPath: root,
		Config: map[string]any{"owner": "api", "cleanup": "after_result_and_retention"},
	}
	// The worker only knows go/cpp/c/python; map the internal slugs.
	language, ok := WireLanguage(stored.Language)
	if !ok {
		return Job{}, Transfer{}, ErrInvalidSubmission
	}
	sourceRef, err := writeTempObject(root, "source.txt", source)
	if err != nil {
		return Job{}, transfer, err
	}
	job := Job{
		JobID: revision.JobID.String(), SubmissionID: stored.ID.String(), RevisionNo: revision.RevisionNo,
		RunID: uuid.NewString(), Attempt: revision.RevisionNo, ProblemID: stored.ProblemID.String(),
		ProblemType: problemRevision.TypeCode, Language: language, Source: sourceRef,
		Limits: Limits{
			CPUMs: int64(problemRevision.TimeLimitMS), WallMs: int64(problemRevision.TimeLimitMS * 2),
			// Protocol v2 memory limit is bytes; problem limits are KB.
			MemoryBytes: int64(problemRevision.MemoryLimitKB) * 1024, OutputBytes: 64 * 1024 * 1024,
			Processes: 64,
		},
		Transfer: &TransferConfig{Kind: TransferKindTempDir, RootPath: root},
	}
	for _, group := range testdata.Groups {
		for _, testCase := range group.Cases {
			remoteCase := Test{CaseID: testCase.ID.String()}
			if testCase.Input.Text != "" || testCase.Input.FileID != uuid.Nil {
				if testCase.Input.FileID != uuid.Nil && testCase.Input.Text == "" {
					return Job{}, transfer, ErrInvalidSubmission
				}
				ref, err := writeTempObject(root, filepath.Join("cases", testCase.ID.String(), "input.txt"), testCase.Input.Text)
				if err != nil {
					return Job{}, transfer, err
				}
				remoteCase.Input = &ref
			}
			if testCase.ExpectedOutput.Text != "" || testCase.ExpectedOutput.FileID != uuid.Nil {
				if testCase.ExpectedOutput.FileID != uuid.Nil && testCase.ExpectedOutput.Text == "" {
					return Job{}, transfer, ErrInvalidSubmission
				}
				ref, err := writeTempObject(root, filepath.Join("cases", testCase.ID.String(), "expected.txt"), testCase.ExpectedOutput.Text)
				if err != nil {
					return Job{}, transfer, err
				}
				remoteCase.ExpectedOutput = &ref
				// Uniform token checker: fixtures may legally differ in
				// trailing whitespace, which byte-exact comparison would
				// turn into wrong answers.
				remoteCase.Checker = TokenChecker()
			}
			job.Tests = append(job.Tests, remoteCase)
		}
	}
	if err := job.Validate(); err != nil {
		return Job{}, transfer, err
	}
	return job, transfer, nil
}

func writeTempObject(root, relative, content string) (AssetRef, error) {
	if err := validateTempRelativePath(relative); err != nil {
		return AssetRef{}, err
	}
	path := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return AssetRef{}, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return AssetRef{}, err
	}
	if _, err := file.WriteString(content); err != nil {
		_ = file.Close()
		return AssetRef{}, err
	}
	if err := file.Close(); err != nil {
		return AssetRef{}, err
	}
	sum := sha256.Sum256([]byte(content))
	return AssetRef{
		TransferKind: TransferKindTempFile, Path: relative,
		SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(content)),
	}, nil
}

func ensureTempRoot(root string) error {
	if err := validateTempRoot(root); err != nil {
		return err
	}
	parent := filepath.Dir(root)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(root, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	physicalParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return err
	}
	if physicalRoot != root || physicalParent != parent {
		return errors.New("temporary transfer root must not traverse a symlink")
	}
	return os.Chmod(root, 0o700)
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
	_, _ = sum.Write([]byte(input.ProblemSlug))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(input.Language))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(fmt.Sprintf("%d:%d", len(input.SourceText), len(input.IdempotencyKey))))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(input.SourceText))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(fmt.Sprintf("%t", isOpen)))
	return hex.EncodeToString(sum.Sum(nil))
}

func validSubmissionLanguage(language string) bool {
	return language == "python3" || language == "go" || language == "cpp17"
}

func validRevisionReason(reason string) bool {
	return len(strings.TrimSpace(reason)) <= 2048
}

func statusFromVerdict(verdict string) SubmissionStatus {
	switch normalizeVerdict(verdict) {
	case "accepted", "wrong_answer", "time_limit", "memory_limit", "output_limit_exceeded", "runtime_error", "compile_error":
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
// artifacts (per problem type).  Snapshots predate the contract for older
// revisions — there the legacy shape (percentage scores, no artifacts) is
// kept verbatim.
func (s *Service) caseRecordsFromResultLocked(submissionID uuid.UUID, snapshot *scoreSnapshot, results []CaseResult) []CaseRecord {
	if results == nil {
		return nil
	}
	out := make([]CaseRecord, 0, len(results))
	for _, result := range results {
		status := result.Status
		if status == "" {
			status = string(statusFromVerdict(result.Verdict))
		}
		memory := result.MemoryKB
		if memory == 0 {
			memory = result.PeakMemoryKB
		}
		message := result.CheckerMessage
		if message == "" {
			message = result.Message
		}
		record := CaseRecord{
			CaseID: result.CaseID, CaseNo: result.CaseNo, Status: status,
			Verdict: normalizeVerdict(result.Verdict), VerdictCode: VerdictCode(result.Verdict),
			Score:  result.Score,
			TimeMS: result.TimeMS, WallTimeMS: result.WallTimeMS, MemoryKB: memory,
			ExitCode: result.ExitCode, CheckerMessage: message, Sandbox: result.Sandbox,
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
	if !validVerdict(result.Verdict) || result.Score < 0 || result.Score > 100 ||
		result.TotalTimeMS < 0 || result.PeakMemoryKB < 0 {
		return false
	}
	if result.CaseCount < 1 || len(result.CaseResults) != result.CaseCount ||
		len(expectedCaseIDs) != len(result.CaseResults) {
		return false
	}
	for i, item := range result.CaseResults {
		// The deployed worker reports verdict per case and omits status
		// entirely; status is optional and derived from the verdict when
		// persisted.  Memory may arrive as peak_memory_kb (canonical) or
		// memory_kb (legacy alias) — both must be sane.
		if item.JobID != result.JobID || item.RunID != result.RunID ||
			item.CaseNo != i+1 || item.CaseID != expectedCaseIDs[i] ||
			!validVerdict(item.Verdict) ||
			item.Score < 0 || item.Score > 100 || item.TimeMS < 0 ||
			item.WallTimeMS < 0 || item.MemoryKB < 0 || item.PeakMemoryKB < 0 || item.OutputBytes < 0 {
			return false
		}
		if len(item.CheckerMessage) > 4096 || len(item.Message) > 4096 || len(item.Sandbox) > 128 {
			return false
		}
	}
	return true
}

func validVerdict(verdict string) bool {
	switch normalizeVerdict(verdict) {
	case "accepted", "wrong_answer", "time_limit", "memory_limit", "output_limit_exceeded",
		"runtime_error", "compile_error", "system_error":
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
	if stored.currentRevision().IsOpenSource {
		return "open"
	}
	if canSee {
		if actor == stored.UserID {
			return "owner"
		}
		if s.identities.IsAdmin(actor) {
			return "admin"
		}
		if stored.TeamID != uuid.Nil {
			return "team"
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

// resolveTestData hydrates a private copy only for the internal judge adapter.
// Public download policy never grants or restricts worker material access.
func (s *Service) resolveTestData(ctx context.Context, slug string, revision problem.TestDataRevision) (problem.TestDataRevision, error) {
	revision.Groups = append([]problem.Group(nil), revision.Groups...)
	for gi := range revision.Groups {
		g := &revision.Groups[gi]
		g.Cases = append([]problem.Case(nil), g.Cases...)
		for ci := range g.Cases {
			for _, asset := range []*problem.Asset{&g.Cases[ci].Input, &g.Cases[ci].ExpectedOutput} {
				if asset.FileID == uuid.Nil {
					continue
				}
				if s.objects == nil {
					return problem.TestDataRevision{}, ErrInvalidSubmission
				}
				content, err := s.objects.GetTestData(ctx, slug, asset.FileID.String())
				if err != nil {
					return problem.TestDataRevision{}, ErrJudgeUnavailable
				}
				asset.Text = content
			}
		}
	}
	return revision, nil
}
