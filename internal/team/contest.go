package team

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Cursor helpers for contest listings (same opaque scheme as content lists).
func parseListCursor(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	decoded, err := base64.URLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return 0, ErrInvalidInput
	}
	offset, err := strconv.Atoi(strings.TrimPrefix(string(decoded), "o:"))
	if err != nil || offset < 0 {
		return 0, ErrInvalidInput
	}
	return offset, nil
}

func encodeListCursor(offset int) string {
	if offset < 0 {
		return ""
	}
	return base64.URLEncoding.EncodeToString([]byte(fmt.Sprintf("o:%d", offset)))
}

var (
	ErrContestNotFound   = errors.New("contest not found")
	ErrNotRegistered     = errors.New("contest registration required")
	ErrAlreadyRegistered = errors.New("already registered for this contest")
	ErrContestNotRunning = errors.New("contest is not running")
	ErrSubmissionLimit   = errors.New("contest submission limit reached")
	ErrScoreboardHidden  = errors.New("scoreboard is hidden by contest policy")
)

type ContestFormat string

const (
	FormatFullyOpen ContestFormat = "fully_open"
	FormatCSP       ContestFormat = "csp"
	FormatNOI       ContestFormat = "noi"
	FormatACM       ContestFormat = "acm"
	FormatCF        ContestFormat = "cf"
)

type ScoreBasis string

const (
	ScoreBasisBest ScoreBasis = "best"
	ScoreBasisLast ScoreBasis = "last"
)

type ScoreboardVisibility string

const (
	ScoreboardLive   ScoreboardVisibility = "live"
	ScoreboardHidden ScoreboardVisibility = "hidden"
	ScoreboardFrozen ScoreboardVisibility = "frozen"
)

type ContestProblem struct {
	Label          string  `json:"label"`
	ProblemSlug    string  `json:"problemSlug"`
	Points         float64 `json:"points"`
	MaxSubmissions int     `json:"maxSubmissions,omitempty"` // 0 = contest default
}

type Contest struct {
	ACLRevisionID            uuid.UUID            `json:"aclRevisionId"`
	ID                       uuid.UUID            `json:"id"`
	TeamID                   uuid.UUID            `json:"-"`
	ConfigRevision           int                  `json:"configVersion"`
	Name                     string               `json:"name"`
	Slug                     string               `json:"slug,omitempty"`
	StartsAt                 time.Time            `json:"startsAt"`
	EndsAt                   time.Time            `json:"endsAt"`
	Format                   ContestFormat        `json:"format"`
	ScoreBasis               ScoreBasis           `json:"scoreBasis"`
	ScoreboardVisibility     ScoreboardVisibility `json:"scoreboardVisibility"`
	OwnScoreVisible          bool                 `json:"ownScoreVisible"`
	FreezeMinutes            int                  `json:"freezeMinutes,omitempty"`
	ScoreboardUnfrozenAt     *time.Time           `json:"scoreboardUnfrozenAt,omitempty"`
	PenaltyMinutes           int                  `json:"penaltyMinutes"`
	PenaltyMode              string               `json:"penaltyMode"`
	Description              string               `json:"description"`
	MaxSubmissionsPerProblem int                  `json:"maxSubmissionsPerProblem,omitempty"`
	Problems                 []ContestProblem     `json:"problems"`
	CreatedBy                uuid.UUID            `json:"createdBy"`
	CreatedAt                time.Time            `json:"createdAt"`
	DeletedAt                *time.Time           `json:"deletedAt,omitempty"`
	DeletedBy                *uuid.UUID           `json:"deletedBy,omitempty"`
	DeletedReason            string               `json:"deletedReason,omitempty"`
}

func (c Contest) MarshalJSON() ([]byte, error) {
	type contestAlias Contest
	var teamID *uuid.UUID
	if c.TeamID != uuid.Nil {
		id := c.TeamID
		teamID = &id
	}
	return json.Marshal(struct {
		*contestAlias
		TeamID *uuid.UUID `json:"teamId,omitempty"`
	}{contestAlias: (*contestAlias)(&c), TeamID: teamID})
}

func (c *Contest) UnmarshalJSON(data []byte) error {
	type contestAlias Contest
	value := struct {
		*contestAlias
		TeamID *uuid.UUID `json:"teamId"`
	}{contestAlias: (*contestAlias)(c)}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if value.TeamID != nil {
		c.TeamID = *value.TeamID
	}
	return nil
}

// Running reports whether now is inside the contest window [starts, ends).
func (c Contest) Running(now time.Time) bool {
	return !now.Before(c.StartsAt) && now.Before(c.EndsAt)
}

// SubmissionSource feeds judge results into the derived scoreboard.
type SubmissionSource interface {
	ContestSubmissions(contestID uuid.UUID) []ContestSubmission
}

// VirtualSubmissionSource optionally feeds submissions scoped to a single
// virtual participation session.
type VirtualSubmissionSource interface {
	VirtualContestSubmissions(contestID, virtualID uuid.UUID) []ContestSubmission
}

type ContestSubmission struct {
	ID          uuid.UUID  `json:"id"`
	UserID      uuid.UUID  `json:"userId"`
	ProblemSlug string     `json:"problemSlug"`
	CreatedAt   time.Time  `json:"createdAt"`
	Status      string     `json:"status"`
	Verdict     string     `json:"verdict"`
	Score       float64    `json:"score"`
	VerdictCode string     `json:"verdictCode"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
	TotalTimeMS int64      `json:"totalTimeMs"`
}

type ContestInput struct {
	TeamID                   uuid.UUID
	Name                     string
	Slug                     string
	StartsAt                 time.Time
	EndsAt                   time.Time
	Format                   ContestFormat
	FreezeMinutes            int
	PenaltyMinutes           int
	PenaltyMode              string
	Description              string
	MaxSubmissionsPerProblem int
	Problems                 []ContestProblem
	// AuthorizedProblemIDs binds API-authorized new problem slugs to stable IDs.
	// This is server-only input and is checked in the write transaction.
	AuthorizedProblemIDs map[string]uuid.UUID
	// Now overrides time.Now for the creation timestamp in tests.
	Now    time.Time
	Grants []ContestGrant
}

// formatDefaults mirror the contract table in docs/domain-authorization.md.
var formatDefaults = map[ContestFormat]struct {
	basis    ScoreBasis
	board    ScoreboardVisibility
	ownScore bool
}{
	FormatFullyOpen: {ScoreBasisBest, ScoreboardLive, true},
	FormatCSP:       {ScoreBasisLast, ScoreboardHidden, false},
	FormatNOI:       {ScoreBasisBest, ScoreboardHidden, true},
	FormatACM:       {ScoreBasisBest, ScoreboardFrozen, true},
	FormatCF:        {ScoreBasisBest, ScoreboardFrozen, true},
}

// CreateContest validates the rules snapshot and registers the contest; the
// creator retains immutable ownership.  Requires contest.create in the
// domain (or platform admin).
func (s *Service) CreateContest(actor uuid.UUID, input ContestInput) (Contest, error) {
	if len(input.Grants) > 100 {
		return Contest{}, ErrInvalidInput
	}
	if s.db != nil {
		subjects := make([]ContestGrantSubject, 0, len(input.Grants))
		for _, g := range input.Grants {
			subjects = append(subjects, ContestGrantSubject{g.SubjectKind, g.SubjectID})
		}
		if err := s.validateContestSubjects(subjects); err != nil {
			return Contest{}, err
		}
	}
	if s.db != nil {
		var dbResult0 Contest
		var dbResult1 error
		databaseError := s.runDatabase("", actor, true, "CreateContest", "", func(rows *Service) error {
			if rows.db != nil {
				identities, ok := rows.identities.(transactionIdentities)
				if !ok {
					return ErrContestConfigConflict
				}
				if err := verifyAuthorizedContestProblems(identities.tx, input.Problems, nil, input.AuthorizedProblemIDs); err != nil {
					return err
				}
			}
			dbResult0, dbResult1 = rows.CreateContest(actor, input)
			if dbResult1 == nil {
				dbResult0.ConfigRevision = 1
				rows.contests[dbResult0.ID].ConfigRevision = 1
				rows.pendingContestConfig = append(rows.pendingContestConfig, newContestConfigRevision(dbResult0, actor, "create contest configuration", 1))
			}
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	now := input.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	created, err := buildContest(actor, input, now)
	if err != nil {
		return Contest{}, err
	}
	// A contest may be unassigned or linked to one team. Team membership alone
	// never grants contest access; recipients are evaluated through its ACL.
	if !s.identities.IsAdmin(actor) {
		if input.TeamID == uuid.Nil {
			if !s.AllowedByDefault(actor, uuid.Nil, PermContestCreate) {
				return Contest{}, ErrForbidden
			}
		} else if !s.Authorized(actor, input.TeamID, PermContestCreate) {
			return Contest{}, ErrForbidden
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if input.TeamID != uuid.Nil && s.teams[input.TeamID] == nil {
		return Contest{}, ErrNotFound
	}
	if created.Slug != "" {
		if _, taken := s.bySlug[created.Slug]; taken {
			return Contest{}, ErrInvalidInput
		}
	}
	items := make([]ContestGrant, 0, len(input.Grants)+2)
	if created.TeamID != uuid.Nil {
		items = append(items,
			ContestGrant{SubjectKind: "team", SubjectID: created.TeamID, Permission: "view", Effect: "allow"},
			ContestGrant{SubjectKind: "team", SubjectID: created.TeamID, TeamRoles: []Role{RoleAdmin, RoleSuperAdmin, RoleOwner}, Permission: "edit", Effect: "allow"},
		)
	}
	items = append(items, input.Grants...)
	for i := range items {
		g := &items[i]
		if g.Permission != "view" && g.Permission != "edit" && g.Permission != "batch_test" || g.Effect != "allow" && g.Effect != "deny" || g.SubjectKind != "user" && g.SubjectKind != "team" && g.SubjectKind != "sitewide" {
			return Contest{}, ErrInvalidInput
		}
		if g.SubjectKind == "user" && (g.SubjectID == uuid.Nil || len(g.TeamRoles) > 0 || !s.identities.IsActiveUser(g.SubjectID)) || g.SubjectKind == "team" && g.SubjectID == uuid.Nil || g.SubjectKind == "sitewide" && g.SubjectID != uuid.Nil || g.ExpiresAt != nil && !g.ExpiresAt.After(time.Now().UTC()) {
			return Contest{}, ErrInvalidInput
		}
		slices.Sort(g.TeamRoles)
		for j, role := range g.TeamRoles {
			if role != RoleMember && role != RoleAdmin && role != RoleSuperAdmin && role != RoleOwner || j > 0 && role == g.TeamRoles[j-1] {
				return Contest{}, ErrInvalidInput
			}
		}
		g.ID = uuid.New()
		g.ContestID = created.ID
		g.CreatedBy = actor
		g.CreatedAt = time.Now().UTC()
	}
	created.ConfigRevision = 1
	s.appendContestACL(&created, actor, "create contest authorization", items)
	s.contests[created.ID] = &created
	if created.Slug != "" {
		s.bySlug[created.Slug] = created.ID
	}
	if s.participants[created.ID] == nil {
		s.participants[created.ID] = map[uuid.UUID]bool{}
	}
	s.participants[created.ID][actor] = true
	return created, nil
}

func buildContest(actor uuid.UUID, input ContestInput, now time.Time) (Contest, error) {
	input.Name = strings.TrimSpace(input.Name)
	if actor == uuid.Nil || input.Name == "" || len(input.Name) > 128 {
		return Contest{}, ErrInvalidInput
	}
	defaults, ok := formatDefaults[input.Format]
	if !ok {
		return Contest{}, ErrInvalidInput
	}
	if input.StartsAt.IsZero() || input.EndsAt.IsZero() || !input.EndsAt.After(input.StartsAt) {
		return Contest{}, ErrInvalidInput
	}
	if input.FreezeMinutes < 0 || input.FreezeMinutes > 525600 || input.PenaltyMinutes < 0 || input.PenaltyMinutes > 525600 || input.MaxSubmissionsPerProblem < 0 {
		return Contest{}, ErrInvalidInput
	}
	if input.Format == FormatNOI && input.MaxSubmissionsPerProblem <= 0 {
		return Contest{}, ErrInvalidInput
	}
	penalty := input.PenaltyMinutes
	freeze := input.FreezeMinutes
	mode := input.PenaltyMode
	if mode == "" {
		mode = "score"
	}
	if (mode != "score" && mode != "submission_lock") || len(input.Description) > 1<<20 {
		return Contest{}, ErrInvalidInput
	}
	labels := make(map[string]struct{}, len(input.Problems))
	slugs := make(map[string]bool, len(input.Problems))
	for _, problem := range input.Problems {
		label := strings.TrimSpace(problem.Label)
		labelKey := strings.ToLower(label)
		slug := strings.ToLower(strings.TrimSpace(problem.ProblemSlug))
		if label == "" || len(label) > 16 || slug == "" || problem.Points < 0 || problem.MaxSubmissions < 0 || slugs[slug] {
			return Contest{}, ErrInvalidInput
		}
		if _, duplicate := labels[labelKey]; duplicate {
			return Contest{}, ErrInvalidInput
		}
		labels[labelKey] = struct{}{}
		slugs[slug] = true
	}
	if len(input.Problems) == 0 {
		return Contest{}, ErrInvalidInput
	}
	problems := make([]ContestProblem, len(input.Problems))
	copy(problems, input.Problems)
	for i := range problems {
		problems[i].Label = strings.TrimSpace(problems[i].Label)
		problems[i].ProblemSlug = strings.ToLower(strings.TrimSpace(problems[i].ProblemSlug))
	}
	slug := strings.ToLower(strings.TrimSpace(input.Slug))
	if slug != "" && !validTeamSlug(slug) {
		return Contest{}, ErrInvalidInput
	}
	return Contest{
		ID: uuid.New(), TeamID: input.TeamID, Name: input.Name, Slug: slug,
		StartsAt: input.StartsAt, EndsAt: input.EndsAt,
		Format:     input.Format,
		ScoreBasis: defaults.basis, ScoreboardVisibility: defaults.board,
		OwnScoreVisible: defaults.ownScore, FreezeMinutes: freeze,
		PenaltyMinutes: penalty, MaxSubmissionsPerProblem: input.MaxSubmissionsPerProblem,
		PenaltyMode: mode, Description: input.Description,
		Problems: problems, CreatedBy: actor, CreatedAt: now,
	}, nil
}

// ContestPubliclyVisible reports whether a contest's submissions may appear
// in the public submission plaza: a globally visible contest with a live
// scoreboard and publicly readable own scores (fully_open qualifies; csp/noi
// hide scores, frozen acm boards seal the feed).
func (s *Service) ContestPubliclyVisible(contestID uuid.UUID) bool {
	if s.db != nil {
		var dbResult0 bool
		databaseError := s.runDatabase(contestID.String(), uuid.Nil, false, "ContestPubliclyVisible", "", func(rows *Service) error {
			dbResult0 = rows.ContestPubliclyVisible(contestID)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.contests[contestID]
	if !ok {
		return false
	}
	return c.DeletedAt == nil && s.contestSitewideLocked(c.ID) &&
		c.ScoreboardVisibility == ScoreboardLive && c.OwnScoreVisible
}

// CanViewContest evaluates only individual ownership and the current ACL.
func (s *Service) CanViewContest(actor uuid.UUID, c Contest) bool {
	if s.db != nil {
		var out bool
		err := s.runDatabase(c.ID.String(), actor, false, "CanViewContest", "", func(rows *Service) error { out = rows.CanViewContest(actor, c); return nil })
		return err == nil && out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.contestDecisionLocked(&c, actor).View
}

func (s *Service) Contest(id uuid.UUID) (Contest, bool) {
	if s.db != nil {
		var dbResult0 Contest
		var dbResult1 bool
		databaseError := s.runDatabase(id.String(), uuid.Nil, false, "Contest", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.Contest(id)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0, dbResult1
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.contests[id]
	if !ok {
		return Contest{}, false
	}
	return *c, true
}

// ContestUpdate mutates the contest rules snapshot with current edit permission.
type ContestUpdate struct {
	ExpectedRevision         int
	Name                     *string
	StartsAt                 *time.Time
	EndsAt                   *time.Time
	FreezeMinutes            *int
	PenaltyMinutes           *int
	MaxSubmissionsPerProblem *int
	Description              *string
	Format                   *ContestFormat
	PenaltyMode              *string
	Problems                 *[]ContestProblem
	// AuthorizedProblemIDs binds newly associated slugs to the IDs authorized by the API.
	AuthorizedProblemIDs map[string]uuid.UUID
	Reason               string
}

func (s *Service) UpdateContest(actor, contestID uuid.UUID, update ContestUpdate) (Contest, error) {
	if s.db != nil {
		var dbResult0 Contest
		var dbResult1 error
		databaseError := s.runDatabase(contestID.String(), actor, true, "UpdateContest", update.Reason, func(rows *Service) error {
			current := rows.contests[contestID]
			if current == nil || current.DeletedAt != nil {
				return ErrContestNotFound
			}
			if !rows.isContestManagerLocked(current, actor) {
				return ErrForbidden
			}
			if update.ExpectedRevision != 0 && current.ConfigRevision != update.ExpectedRevision {
				return ErrContestConfigConflict
			}
			if update.Problems != nil {
				identities, ok := rows.identities.(transactionIdentities)
				if !ok {
					return ErrContestConfigConflict
				}
				var lockedRaw []byte
				if err := identities.tx.QueryRow(`SELECT data FROM contest.contests WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, contestID.String()).Scan(&lockedRaw); err != nil {
					return err
				}
				var locked Contest
				if err := json.Unmarshal(lockedRaw, &locked); err != nil {
					return err
				}
				if locked.ConfigRevision != current.ConfigRevision {
					return ErrContestConfigConflict
				}
				current = &locked
				rows.contests[contestID] = current
				if err := verifyAuthorizedContestProblems(identities.tx, *update.Problems, current.Problems, update.AuthorizedProblemIDs); err != nil {
					return err
				}
			}
			before := contestConfig(*current)
			dbResult0, dbResult1 = rows.UpdateContest(actor, contestID, update)
			if dbResult1 == nil {
				after := contestConfig(dbResult0)
				if !contestConfigsEqual(before, after) {
					dbResult0.ConfigRevision = current.ConfigRevision + 1
					rows.contests[contestID].ConfigRevision = dbResult0.ConfigRevision
					rows.pendingContestConfig = append(rows.pendingContestConfig, newContestConfigRevision(dbResult0, actor, update.Reason, dbResult0.ConfigRevision))
				}
			}
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if strings.TrimSpace(update.Reason) == "" || len(update.Reason) > 2048 {
		return Contest{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.contests[contestID]
	if !ok || current.DeletedAt != nil {
		return Contest{}, ErrContestNotFound
	}
	if !s.isContestManagerLocked(current, actor) {
		return Contest{}, ErrForbidden
	}
	if update.ExpectedRevision != 0 && current.ConfigRevision != update.ExpectedRevision {
		return Contest{}, ErrContestConfigConflict
	}
	before := contestConfig(*current)
	// Validate a copy first: a rejected edit must never partially mutate rules.
	next := *current
	c := &next
	if update.Name != nil {
		name := strings.TrimSpace(*update.Name)
		if name == "" || len(name) > 128 {
			return Contest{}, ErrInvalidInput
		}
		c.Name = name
	}
	if update.StartsAt != nil {
		c.StartsAt = *update.StartsAt
	}
	if update.EndsAt != nil {
		c.EndsAt = *update.EndsAt
	}
	if !c.EndsAt.After(c.StartsAt) {
		return Contest{}, ErrInvalidInput
	}
	if update.FreezeMinutes != nil {
		if *update.FreezeMinutes < 0 {
			return Contest{}, ErrInvalidInput
		}
		c.FreezeMinutes = *update.FreezeMinutes
	}
	if update.PenaltyMinutes != nil {
		if *update.PenaltyMinutes < 0 {
			return Contest{}, ErrInvalidInput
		}
		c.PenaltyMinutes = *update.PenaltyMinutes
	}
	if update.MaxSubmissionsPerProblem != nil {
		if *update.MaxSubmissionsPerProblem < 0 {
			return Contest{}, ErrInvalidInput
		}
		c.MaxSubmissionsPerProblem = *update.MaxSubmissionsPerProblem
	}
	if update.Description != nil {
		c.Description = *update.Description
	}
	if update.Format != nil {
		c.Format = *update.Format
	}
	if update.PenaltyMode != nil {
		c.PenaltyMode = *update.PenaltyMode
	}
	if update.Problems != nil {
		c.Problems = append([]ContestProblem(nil), (*update.Problems)...)
	}
	validated, err := buildContest(c.CreatedBy, ContestInput{
		TeamID: c.TeamID, Name: c.Name, Slug: c.Slug, StartsAt: c.StartsAt, EndsAt: c.EndsAt,
		Format:        c.Format,
		FreezeMinutes: c.FreezeMinutes, PenaltyMinutes: c.PenaltyMinutes, PenaltyMode: c.PenaltyMode,
		Description:              c.Description,
		MaxSubmissionsPerProblem: c.MaxSubmissionsPerProblem, Problems: c.Problems,
	}, time.Now().UTC())
	if err != nil {
		return Contest{}, err
	}
	validated.ID, validated.CreatedBy, validated.CreatedAt = c.ID, c.CreatedBy, c.CreatedAt
	validated.ScoreboardUnfrozenAt = c.ScoreboardUnfrozenAt
	validated.ACLRevisionID = c.ACLRevisionID
	validated.ConfigRevision = c.ConfigRevision
	if !contestConfigsEqual(before, contestConfig(validated)) {
		validated.ConfigRevision++
	}
	s.contests[contestID] = &validated
	return validated, nil
}

// DeleteContest retracts a contest logically with current edit permission.
func (s *Service) DeleteContest(actor, contestID uuid.UUID, reason string) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(contestID.String(), actor, true, "DeleteContest", reason, func(rows *Service) error {
			dbResult0 = rows.DeleteContest(actor, contestID, reason)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.contests[contestID]
	if !ok {
		return ErrContestNotFound
	}
	if !s.isContestManagerLocked(c, actor) {
		return ErrForbidden
	}
	if c.DeletedAt == nil {
		now := time.Now().UTC()
		c.DeletedAt = &now
		deletedBy := actor
		c.DeletedBy = &deletedBy
		c.DeletedReason = reason
	}
	return nil
}

func (s *Service) isContestManagerLocked(c *Contest, actor uuid.UUID) bool {
	return s.contestDecisionLocked(c, actor).Edit
}

// ContestListQuery is the contest listing contract (q, sort, order, limit,
// cursor, owner/participant filters).
type ContestListQuery struct {
	ProblemSlug string
	Page        int
	PageSize    int
	Q           string
	Sort        string // createdAt | startsAt | updatedAt
	Order       string // asc | desc
	Limit       int
	Cursor      string
	// OwnerID filters by createdBy ("my contests"); ParticipantID lists
	// contests this user registered for, still subject to caller visibility.
	OwnerID       uuid.UUID
	ParticipantID uuid.UUID
}

// ContestPage is one cursor page of contests.
type ContestListItem struct {
	Contest
	Sitewide bool `json:"sitewide"`
}

func (item ContestListItem) MarshalJSON() ([]byte, error) {
	raw, err := item.Contest.MarshalJSON()
	if err != nil {
		return nil, err
	}
	fields := map[string]json.RawMessage{}
	if err = json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	fields["sitewide"], err = json.Marshal(item.Sitewide)
	if err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

type ContestPage struct {
	Total      int               `json:"total"`
	Page       int               `json:"page,omitempty"`
	PageSize   int               `json:"pageSize,omitempty"`
	Items      []ContestListItem `json:"items"`
	NextCursor string            `json:"nextCursor"`
}

// ListContests applies the current resource ACL before pagination.
func (s *Service) ListContests(actor uuid.UUID, query ContestListQuery, teamFilter *uuid.UUID) (ContestPage, error) {
	if s.db != nil {
		return s.listContestsDatabase(actor, query, teamFilter)
	}

	if query.Sort == "" {
		query.Sort = "createdAt"
	}
	if query.Order == "" {
		query.Order = "desc"
	}
	if query.Order != "asc" && query.Order != "desc" {
		return ContestPage{}, ErrInvalidInput
	}
	if query.Sort != "createdAt" && query.Sort != "startsAt" {
		return ContestPage{}, ErrInvalidInput
	}
	if len(query.Q) > 256 {
		return ContestPage{}, ErrInvalidInput
	}
	offset, err := parseListCursor(query.Cursor)
	if err != nil {
		return ContestPage{}, err
	}
	if query.Limit <= 0 {
		query.Limit = 20
	}
	if query.Limit > 100 {
		query.Limit = 100
	}
	if query.PageSize > 0 {
		query.Page = max(1, query.Page)
		query.Limit = min(query.PageSize, 100)
		query.PageSize = query.Limit
		offset = int(^uint(0) >> 1)
		if query.Page-1 <= offset/query.Limit {
			offset = (query.Page - 1) * query.Limit
		}
	}
	needle := strings.ToLower(query.Q)
	s.mu.RLock()
	items := make([]ContestListItem, 0, 8)
	for _, c := range s.contests {
		if c.DeletedAt != nil {
			continue
		}
		if teamFilter != nil && *teamFilter != uuid.Nil {
			if c.TeamID != *teamFilter {
				continue
			}
		}
		if query.OwnerID != uuid.Nil && c.CreatedBy != query.OwnerID {
			continue
		}
		if query.ProblemSlug != "" {
			matched := false
			for _, linked := range c.Problems {
				if linked.ProblemSlug == query.ProblemSlug {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if query.ParticipantID != uuid.Nil {
			if _, registered := s.participants[c.ID][query.ParticipantID]; !registered {
				continue
			}
		}
		baselineView := s.contestDecisionLocked(c, actor).View
		if !baselineView {
			continue
		}

		if needle != "" && !strings.Contains(strings.ToLower(c.Name), needle) {
			continue
		}
		item := *c
		items = append(items, ContestListItem{Contest: item, Sitewide: s.contestSitewideLocked(c.ID)})
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool {
		var aTime, bTime time.Time
		if query.Sort == "startsAt" {
			aTime, bTime = items[i].StartsAt, items[j].StartsAt
		} else {
			aTime, bTime = items[i].CreatedAt, items[j].CreatedAt
		}
		if !aTime.Equal(bTime) {
			if query.Order == "desc" {
				return aTime.After(bTime)
			}
			return aTime.Before(bTime)
		}
		return items[i].ID.String() < items[j].ID.String()
	})
	offset = min(offset, len(items))
	end := offset + min(query.Limit, len(items)-offset)
	if end > len(items) {
		end = len(items)
	}
	next := ""
	if end < len(items) {
		next = encodeListCursor(end)
	}
	return ContestPage{Items: items[offset:end], NextCursor: next, Total: len(items), Page: query.Page, PageSize: query.PageSize}, nil
}

// ContestProblemByLabel resolves a contest problem label (A, B, C, ...) to
// its linked problem so callers can count prior submissions before the
// capped submit gate runs.
func (s *Service) ContestProblemByLabel(contestID uuid.UUID, label string) (ContestProblem, bool) {
	if s.db != nil {
		var dbResult0 ContestProblem
		var dbResult1 bool
		databaseError := s.runDatabase(contestID.String(), uuid.Nil, false, "ContestProblemByLabel", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.ContestProblemByLabel(contestID, label)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0, dbResult1
	}

	label = strings.TrimSpace(label)
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.contests[contestID]
	if !ok {
		return ContestProblem{}, false
	}
	for _, problem := range c.Problems {
		if strings.EqualFold(problem.Label, label) {
			return problem, true
		}
	}
	return ContestProblem{}, false
}

// Register records attendance only; current view permission remains necessary.
func (s *Service) Register(actor, contestID uuid.UUID) error {
	if s.db != nil {
		return s.runDatabase(contestID.String(), actor, true, "Register", "register contest", func(rows *Service) error { return rows.Register(actor, contestID) })
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.contests[contestID]
	if c == nil || !s.contestDecisionLocked(c, actor).View {
		return ErrForbidden
	}
	if s.participants[contestID] == nil {
		s.participants[contestID] = map[uuid.UUID]bool{}
	}
	if _, ok := s.participants[contestID][actor]; ok {
		return ErrAlreadyRegistered
	}
	s.participants[contestID][actor] = true
	return nil
}

// Withdraw records an attendance withdrawal without changing the ACL.
func (s *Service) Withdraw(actor, contestID uuid.UUID, reason string) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(contestID.String(), actor, true, "Withdraw", reason, func(rows *Service) error {
			dbResult0 = rows.Withdraw(actor, contestID, reason)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.contests[contestID]; !ok {
		return ErrContestNotFound
	}
	if _, exists := s.participants[contestID][actor]; !exists {
		return ErrNotRegistered
	}
	delete(s.participants[contestID], actor)
	return nil
}

func (s *Service) ContestRegistered(contestID, user uuid.UUID) bool {
	if s.db != nil {
		var found bool
		err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM contest.participants WHERE parent_id=$1 AND id=$2 AND deleted_at IS NULL)`, contestID.String(), user.String()).Scan(&found)
		return err == nil && found
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.participants[contestID][user]
}

// autoRegisterLocked expects s.mu to be held.
func (s *Service) autoRegisterLocked(contestID, actor uuid.UUID) error {
	if s.participants[contestID] == nil {
		s.participants[contestID] = map[uuid.UUID]bool{}
	}
	s.participants[contestID][actor] = true
	return nil
}

// ResolveSubmitTarget validates a contest submission and returns the linked
// problem.  This is the temporary-privilege gate: registered participants
// may read and submit the contest's problems — including private ones —
// while the contest runs; existing is the caller's submission count for the
// target problem so caps are enforced before the judge pipeline starts.
func (s *Service) ResolveSubmitTarget(actor, contestID uuid.UUID, label string, existing int, now time.Time) (ContestProblem, Contest, error) {
	if s.db != nil {
		var dbResult0 ContestProblem
		var dbResult1 Contest
		var dbResult2 error
		databaseError := s.runDatabase(contestID.String(), actor, true, "ResolveSubmitTarget", "", func(rows *Service) error {
			dbResult0, dbResult1, dbResult2 = rows.ResolveSubmitTarget(actor, contestID, label, existing, now)
			return dbResult2
		})
		if databaseError != nil {
			return dbResult0, dbResult1, databaseError
		}
		return dbResult0, dbResult1, dbResult2
	}

	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
		return ContestProblem{}, Contest{}, ErrForbidden
	}
	access, accessErr := s.ContestAccess(actor, contestID, now)
	// Write lock: a first submission records attendance below, and map
	// mutation under a read lock would race.
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.contests[contestID]
	if !ok || c.DeletedAt != nil {
		return ContestProblem{}, Contest{}, ErrContestNotFound
	}
	if !c.Running(now) {
		return ContestProblem{}, Contest{}, ErrContestNotRunning
	}
	if accessErr != nil {
		return ContestProblem{}, Contest{}, accessErr
	}
	if !access.Submit {
		return ContestProblem{}, Contest{}, ErrForbidden
	}
	label = strings.TrimSpace(label)
	for _, problem := range c.Problems {
		if !strings.EqualFold(problem.Label, label) {
			continue
		}
		cap := c.MaxSubmissionsPerProblem
		if problem.MaxSubmissions > 0 && (cap == 0 || problem.MaxSubmissions < cap) {
			cap = problem.MaxSubmissions
		}
		if cap > 0 && existing >= cap {
			return ContestProblem{}, Contest{}, ErrSubmissionLimit
		}
		if _, registered := s.participants[contestID][actor]; !registered {
			if err := s.autoRegisterLocked(contestID, actor); err != nil {
				return ContestProblem{}, Contest{}, err
			}
		}
		return problem, *c, nil
	}
	return ContestProblem{}, Contest{}, ErrContestNotFound
}

// HasActiveContestProblem keeps registered contestants on the contest submit
// path. It never grants ordinary problem access or ordinary submission rights.
func (s *Service) HasActiveContestProblem(actor uuid.UUID, problemSlug string, now time.Time) bool {
	if s.db != nil {
		var dbResult0 bool
		databaseError := s.runDatabase("", actor, false, "HasActiveContestProblem", "", func(rows *Service) error {
			dbResult0 = rows.HasActiveContestProblem(actor, problemSlug, now)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.contests {
		if c.DeletedAt != nil || !c.Running(now) || !s.contestDecisionLocked(c, actor).View || s.isContestManagerLocked(c, actor) {
			continue
		}
		linked := false
		for _, problem := range c.Problems {
			if problem.ProblemSlug == problemSlug {
				linked = true
				break
			}
		}
		if !linked {
			continue
		}
		if role, registered := s.participants[c.ID][actor]; registered && role == true {
			return true
		}
	}
	return false
}

// UnfreezeScoreboard lets contest managers reveal a frozen ACM board early.
func (s *Service) UnfreezeScoreboard(actor, contestID uuid.UUID) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(contestID.String(), actor, true, "UnfreezeScoreboard", "", func(rows *Service) error {
			dbResult0 = rows.UnfreezeScoreboard(actor, contestID)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.contests[contestID]
	if !ok {
		return ErrContestNotFound
	}
	if !s.isContestManagerLocked(c, actor) {
		return ErrForbidden
	}

	now := time.Now().UTC()
	c.ScoreboardUnfrozenAt = &now
	return nil
}

// ---------------------------------------------------------------------------
// Scoreboard

type FreezeInfo struct {
	IsFrozen        bool       `json:"isFrozen"`
	FreezeStartedAt *time.Time `json:"freezeStartedAt,omitempty"`
	UnfrozenAt      *time.Time `json:"unfrozenAt,omitempty"`
	Bypassed        bool       `json:"bypassed"`
}

type ScoreboardProblemEntry struct {
	SubmissionID   *uuid.UUID `json:"submissionId,omitempty"`
	RuntimeMS      int64      `json:"runtimeMs"`
	Label          string     `json:"label"`
	Score          float64    `json:"score"`
	IsSolved       bool       `json:"isSolved"`
	Attempts       int        `json:"attempts"`
	PenaltyMinutes int        `json:"penaltyMinutes"`
	FirstSolvedAt  *time.Time `json:"firstSolvedAt,omitempty"`
	Frozen         bool       `json:"frozen"`
}

type ScoreboardEntry struct {
	RuntimeMS              int64                    `json:"runtimeMs"`
	Rank                   int                      `json:"rank"`
	UserID                 uuid.UUID                `json:"userId"`
	DisplayName            string                   `json:"displayName,omitempty"`
	IsVirtual              bool                     `json:"isVirtual,omitempty"`
	VirtualParticipationID *uuid.UUID               `json:"virtualParticipationId,omitempty"`
	TotalScore             float64                  `json:"totalScore"`
	SolvedCount            int                      `json:"solvedCount"`
	PenaltyMinutes         int                      `json:"penaltyMinutes"`
	Problems               []ScoreboardProblemEntry `json:"problems"`

	lastImprovedAt time.Time `json:"-"`
}

type Scoreboard struct {
	ContestID   uuid.UUID              `json:"contestId"`
	Format      ContestFormat          `json:"format"`
	GeneratedAt time.Time              `json:"generatedAt"`
	Freeze      FreezeInfo             `json:"freeze"`
	Virtual     *VirtualScoreboardMeta `json:"virtual,omitempty"`
	Entries     []ScoreboardEntry      `json:"entries"`
}

// Scoreboard derives the format-aware ranking from the judge submission
// feed; nothing is stored, so rejudges re-rank automatically.
func (s *Service) Scoreboard(viewer, contestID uuid.UUID, now time.Time) (Scoreboard, error) {
	if s.db != nil {
		var dbResult0 Scoreboard
		var dbResult1 error
		databaseError := s.runDatabase(contestID.String(), viewer, false, "Scoreboard", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.Scoreboard(viewer, contestID, now)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.RLock()
	c, ok := s.contests[contestID]
	if !ok {
		s.mu.RUnlock()
		return Scoreboard{}, ErrContestNotFound
	}
	decision := s.contestDecisionLocked(c, viewer)
	privileged := decision.Edit
	submissions := s.contestSubmissionsLocked(contestID)
	s.mu.RUnlock()
	if !decision.View {
		return Scoreboard{}, ErrForbidden
	}

	board := Scoreboard{
		ContestID: c.ID, Format: c.Format, GeneratedAt: now,
		Entries: []ScoreboardEntry{},
	}

	// csp/noi keep the board sealed until the contest ends; managers and
	// domain/platform admins always see the live board.
	if c.DeletedAt != nil || !privileged && c.ScoreboardVisibility == ScoreboardHidden && now.Before(c.EndsAt) {
		return Scoreboard{}, ErrScoreboardHidden
	}

	freezeStart := time.Time{}
	if c.FreezeMinutes > 0 {
		freezeStart = c.EndsAt.Add(-time.Duration(c.FreezeMinutes) * time.Minute)
	}
	unfrozen := c.EndsAt
	if c.ScoreboardUnfrozenAt != nil && c.ScoreboardUnfrozenAt.Before(unfrozen) {
		unfrozen = *c.ScoreboardUnfrozenAt
	}
	cutoff := time.Time{}
	frozen := false
	if c.ScoreboardVisibility == ScoreboardFrozen && !freezeStart.IsZero() &&
		!now.Before(freezeStart) && now.Before(unfrozen) {
		frozen = !privileged
		if frozen {
			// Masking applies to non-privileged viewers only; managers and
			// admins always score the full submission feed.
			cutoff = freezeStart
		}
	}
	board.Freeze = FreezeInfo{
		IsFrozen: frozen,
		Bypassed: c.ScoreboardVisibility == ScoreboardFrozen && privileged && !freezeStart.IsZero() && now.Before(unfrozen),
	}
	if !freezeStart.IsZero() {
		start, end := freezeStart, unfrozen
		board.Freeze.FreezeStartedAt, board.Freeze.UnfrozenAt = &start, &end
	}

	byUser := map[uuid.UUID][]ContestSubmission{}
	for _, submission := range submissions {
		byUser[submission.UserID] = append(byUser[submission.UserID], submission)
	}
	for userID, items := range byUser {
		sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
		entry := buildScoreboardEntry(*c, userID, items, frozen, cutoff)
		entry.DisplayName = s.identities.DisplayName(userID)
		board.Entries = append(board.Entries, entry)
	}
	sort.Slice(board.Entries, func(i, j int) bool {
		a, b := board.Entries[i], board.Entries[j]
		if c.Format == FormatACM {
			if a.SolvedCount != b.SolvedCount {
				return a.SolvedCount > b.SolvedCount
			}
			if a.PenaltyMinutes != b.PenaltyMinutes {
				return a.PenaltyMinutes < b.PenaltyMinutes
			}
		} else {
			if a.TotalScore != b.TotalScore {
				return a.TotalScore > b.TotalScore
			}
			if a.PenaltyMinutes != b.PenaltyMinutes {
				return a.PenaltyMinutes < b.PenaltyMinutes
			}
			if !a.lastImprovedAt.Equal(b.lastImprovedAt) {
				return a.lastImprovedAt.Before(b.lastImprovedAt)
			}
		}
		return a.UserID.String() < b.UserID.String()
	})
	// Competition ranking: tied entries share a rank.
	for i := range board.Entries {
		if i > 0 && scoreboardTied(*c, board.Entries[i-1], board.Entries[i]) {
			board.Entries[i].Rank = board.Entries[i-1].Rank
		} else {
			board.Entries[i].Rank = i + 1
		}
	}
	return board, nil
}

func scoreboardTied(c Contest, a, b ScoreboardEntry) bool {
	if c.Format == FormatACM {
		return a.SolvedCount == b.SolvedCount && a.PenaltyMinutes == b.PenaltyMinutes
	}
	return a.TotalScore == b.TotalScore && a.PenaltyMinutes == b.PenaltyMinutes && a.lastImprovedAt.Equal(b.lastImprovedAt)
}

func buildScoreboardEntry(c Contest, userID uuid.UUID, items []ContestSubmission, frozen bool, cutoff time.Time) ScoreboardEntry {
	problemIndex := map[string]int{}
	for i, problem := range c.Problems {
		problemIndex[problem.ProblemSlug] = i
	}
	entry := ScoreboardEntry{
		UserID:   userID,
		Problems: make([]ScoreboardProblemEntry, len(c.Problems)),
	}
	for i, problem := range c.Problems {
		entry.Problems[i] = ScoreboardProblemEntry{Label: problem.Label}
	}
	hasLateSubmissions := map[int]bool{}
	finished := make([]ContestSubmission, 0, len(items))
	for _, submission := range items {
		index, linked := problemIndex[submission.ProblemSlug]
		if !linked {
			continue
		}
		if !cutoff.IsZero() && !submission.CreatedAt.Before(cutoff) {
			// Frozen view: submissions inside the freeze window are masked
			// away but remembered so the affected cell can be flagged.
			hasLateSubmissions[index] = true
			continue
		}
		if submission.Status == "done" || submission.Status == "failed" {
			finished = append(finished, submission)
		}
	}
	running := map[int]float64{}
	wrong := map[int]int{}
	for _, submission := range finished {
		index := problemIndex[submission.ProblemSlug]
		target := &entry.Problems[index]
		if penalizedContestSubmission(submission) && !target.IsSolved {
			wrong[index]++
		}
		target.Attempts++
		selected := target.SubmissionID == nil
		switch c.Format {
		case FormatACM:
			if submission.Verdict == "accepted" && !target.IsSolved {
				target.IsSolved = true
				selected = true
				target.Score = c.Problems[index].Points
				solvedAt := submission.CreatedAt
				target.FirstSolvedAt = &solvedAt
				target.PenaltyMinutes = int(submission.CreatedAt.Sub(c.StartsAt).Minutes())
				if c.PenaltyMode != "submission_lock" {
					target.PenaltyMinutes += wrong[index] * c.PenaltyMinutes
				}
			}
		case FormatCSP:
			selected = true
			target.Score = submission.Score // last submission counts
			target.IsSolved = submission.Verdict == "accepted"
			if submission.Verdict == "accepted" && target.FirstSolvedAt == nil {
				solvedAt := submission.CreatedAt
				target.FirstSolvedAt = &solvedAt
			}
		default: // fully_open / noi: best score, first accepted breaks ties
			if submission.Score > target.Score {
				selected = true
				target.Score = submission.Score
			}
			if submission.Verdict == "accepted" && target.FirstSolvedAt == nil {
				solvedAt := submission.CreatedAt
				target.FirstSolvedAt = &solvedAt
				target.IsSolved = true
			}
		}
		if selected {
			id := submission.ID
			target.SubmissionID, target.RuntimeMS = &id, submission.TotalTimeMS
			if c.Format != FormatACM {
				target.PenaltyMinutes = int(submission.CreatedAt.Sub(c.StartsAt).Minutes())
				if c.PenaltyMode != "submission_lock" {
					target.PenaltyMinutes += wrong[index] * c.PenaltyMinutes
				}
			}
		}
		if submission.Score > running[index] {
			running[index] = submission.Score
		}
	}
	for i := range entry.Problems {
		problem := &entry.Problems[i]
		if frozen && hasLateSubmissions[i] {
			problem.Frozen = true
		}
		entry.TotalScore += problem.Score
		entry.RuntimeMS += problem.RuntimeMS
		if problem.IsSolved {
			entry.SolvedCount++
			entry.PenaltyMinutes += problem.PenaltyMinutes
		}
	}
	entry.lastImprovedAt = improvementTime(c, finished, problemIndex, running, entry.TotalScore)
	if c.Format != FormatACM && entry.TotalScore > 0 {
		entry.PenaltyMinutes = int(entry.lastImprovedAt.Sub(c.StartsAt).Minutes())
		if c.PenaltyMode != "submission_lock" {
			for _, count := range wrong {
				entry.PenaltyMinutes += count * c.PenaltyMinutes
			}
		}
	}
	return entry
}

// improvementTime reports when the running best total first reached the
// final total (earliest-solve tiebreak); for last-basis formats it is the
// time of the last finished submission.
func improvementTime(c Contest, finished []ContestSubmission, problemIndex map[string]int, best map[int]float64, total float64) time.Time {
	if total == 0 {
		return time.Time{}
	}
	if c.ScoreBasis == ScoreBasisLast {
		return finished[len(finished)-1].CreatedAt
	}
	running := map[int]float64{}
	for _, submission := range finished {
		index := problemIndex[submission.ProblemSlug]
		if submission.Score > running[index] {
			running[index] = submission.Score
		}
		sum := 0.0
		for _, score := range running {
			sum += score
		}
		if sum >= total {
			return submission.CreatedAt
		}
	}
	_ = best // best totals are recomputed chronologically above
	return time.Time{}
}

func (s *Service) contestSubmissionsLocked(contestID uuid.UUID) []ContestSubmission {
	if s.submissions == nil {
		return nil
	}
	return s.submissions.ContestSubmissions(contestID)
}
