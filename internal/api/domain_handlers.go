package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

// contestProblemStore keeps ordinary reads unchanged and provides explicitly
// scoped inputs for authorized contest submissions.
type contestProblemStore struct {
	judge.ProblemStore
	system systemProblemStore
	teams  *teamModel.Service
}

// systemProblemStore is the internal read surface used only after checking
// the particular contest and linked problem; *problem.Service implements it.
type systemProblemStore interface {
	ExplicitlyDenied(actor uuid.UUID, slug string) bool
	SystemPublishedInputs(slug string) (problem.ProblemDetail, problem.TestDataRevision, error)
}

// ContestInputs grants only the problem linked to this explicitly authorized
// contest. Ordinary Problem/Can/TestData calls use the embedded normal store.
func (s contestProblemStore) ContestInputs(actor, contestID uuid.UUID, slug string) (problem.ProblemDetail, problem.TestDataRevision, error) {
	if err := s.teams.CheckContestSubmission(actor, contestID, slug, time.Now().UTC()); err != nil {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, err
	}
	if s.system.ExplicitlyDenied(actor, slug) {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, teamModel.ErrForbidden
	}
	return s.system.SystemPublishedInputs(slug)
}

func (s contestProblemStore) VirtualContestInputs(actor, contestID, virtualID uuid.UUID, slug string) (problem.ProblemDetail, problem.TestDataRevision, error) {
	if err := s.teams.CheckVirtualSubmission(actor, contestID, virtualID, slug, time.Now().UTC()); err != nil {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, err
	}
	if s.system.ExplicitlyDenied(actor, slug) {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, teamModel.ErrForbidden
	}
	return s.system.SystemPublishedInputs(slug)
}

// contestSubmissionSource adapts the judge feed to the scoreboard source.
type contestSubmissionSource struct {
	judge *judge.Service
	tx    *sql.Tx
}

func (s contestSubmissionSource) WithTransaction(tx *sql.Tx) teamModel.SubmissionSource {
	s.tx = tx
	return s
}

func (s contestSubmissionSource) ContestSubmissions(contestID uuid.UUID) []teamModel.ContestSubmission {
	var items []judge.ContestSubmission
	if s.tx == nil {
		items = s.judge.ContestSubmissions(contestID)
	} else {
		var err error
		items, err = s.judge.ContestSubmissionsInTransaction(s.tx, contestID)
		if err != nil {
			panic(err)
		}
	}
	return convertContestSubmissions(items)
}

func (s contestSubmissionSource) VirtualContestSubmissions(contestID, virtualID uuid.UUID) []teamModel.ContestSubmission {
	var items []judge.ContestSubmission
	if s.tx == nil {
		items = s.judge.VirtualContestSubmissions(contestID, virtualID)
	} else {
		var err error
		items, err = s.judge.VirtualContestSubmissionsInTransaction(s.tx, contestID, virtualID)
		if err != nil {
			panic(err)
		}
	}
	return convertContestSubmissions(items)
}

func convertContestSubmissions(items []judge.ContestSubmission) []teamModel.ContestSubmission {
	out := make([]teamModel.ContestSubmission, 0, len(items))
	for _, item := range items {
		out = append(out, teamModel.ContestSubmission{
			ID: item.ID, UserID: item.UserID, ProblemSlug: item.ProblemSlug,
			CreatedAt: item.CreatedAt, Status: string(item.Status),
			Verdict: item.Verdict, VerdictCode: item.VerdictCode, Score: item.Score, FinishedAt: item.FinishedAt, TotalTimeMS: item.TotalTimeMS,
		})
	}
	return out
}

func (s *Server) writeTeamError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, teamModel.ErrContestACLConflict) {
		httpx.Fail(w, r, 409, "revision_conflict", "contest authorization changed; reload and retry", nil)
		return
	}
	if errors.Is(err, teamModel.ErrContestConfigConflict) {
		httpx.Fail(w, r, 409, "revision_conflict", "contest configuration changed; reload and retry", nil)
		return
	}
	if errors.Is(err, teamModel.ErrContestInvitation) {
		httpx.Fail(w, r, 404, "invitation_unavailable", "invitation is expired, disabled or unavailable", nil)
		return
	}
	if errors.Is(err, teamModel.ErrInvitationPassword) {
		httpx.Fail(w, r, 403, "invitation_password_invalid", "invitation password is incorrect", nil)
		return
	}
	if errors.Is(err, teamModel.ErrInvitationRate) {
		httpx.Fail(w, r, 429, "rate_limited", "too many invitation attempts; retry later", nil)
		return
	}
	var rankErr *teamModel.RankError
	var penaltyErr *teamModel.ContestPenaltyError
	switch {
	case errors.As(err, &penaltyErr):
		httpx.Fail(w, r, http.StatusTooManyRequests, "contest_submission_locked", "this problem is temporarily locked after an unsuccessful submission", map[string]any{"until": penaltyErr.Until})
	case errors.As(err, &rankErr):
		offenders := make([]string, 0, len(rankErr.Offenders))
		for _, id := range rankErr.Offenders {
			offenders = append(offenders, id.String())
		}
		httpx.Fail(w, r, http.StatusForbidden, "permission_hierarchy_violation",
			"actor rank is insufficient for one or more targets", map[string]any{"userIds": offenders})
	case errors.Is(err, teamModel.ErrInvalidInput):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team request", nil)
	case errors.Is(err, teamModel.ErrConflictingMasks):
		httpx.Fail(w, r, http.StatusBadRequest, "conflicting_masks", "allow, deny and clear permissions must be disjoint", nil)
	case errors.Is(err, teamModel.ErrNotFound), errors.Is(err, teamModel.ErrContestNotFound), errors.Is(err, teamModel.ErrVirtualNotFound):
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "team resource not found", nil)
	case errors.Is(err, teamModel.ErrContestNotEnded):
		httpx.Fail(w, r, http.StatusConflict, "contest_not_ended", "virtual participation requires an ended contest", nil)
	case errors.Is(err, teamModel.ErrVirtualAlreadyActive):
		httpx.Fail(w, r, http.StatusConflict, "virtual_already_active", "virtual participation already active for this contest", nil)
	case errors.Is(err, teamModel.ErrVirtualNotUpcoming):
		httpx.Fail(w, r, http.StatusConflict, "virtual_already_started", "virtual participation has already started", nil)
	case errors.Is(err, teamModel.ErrVirtualEnded):
		httpx.Fail(w, r, http.StatusConflict, "virtual_ended", "virtual participation has already ended", nil)
	case errors.Is(err, teamModel.ErrBlacklisted):
		httpx.Fail(w, r, http.StatusForbidden, "team_blacklisted", "user is permanently blacklisted in this team", nil)
	case errors.Is(err, teamModel.ErrJoinClosed):
		httpx.Fail(w, r, http.StatusForbidden, "join_closed", "team does not accept joins", nil)
	case errors.Is(err, teamModel.ErrNotRegistered):
		httpx.Fail(w, r, http.StatusConflict, "not_registered", "contest registration is required", nil)
	case errors.Is(err, teamModel.ErrAlreadyRegistered):
		httpx.Fail(w, r, http.StatusConflict, "already_registered", "already registered for this contest", nil)
	case errors.Is(err, teamModel.ErrOwnerTransferOnly):
		httpx.Fail(w, r, http.StatusForbidden, "owner_immovable", "the team owner cannot be removed; transfer ownership first", nil)
	case errors.Is(err, teamModel.ErrPromotionRequiresSuperAdmin):
		httpx.Fail(w, r, http.StatusForbidden, "promotion_requires_super_admin", "promoting to admin requires a super admin or owner", nil)
	case errors.Is(err, teamModel.ErrContestNotRunning):
		httpx.Fail(w, r, http.StatusForbidden, "contest_not_running", "contest is not running", nil)
	case errors.Is(err, teamModel.ErrSubmissionLimit):
		httpx.Fail(w, r, http.StatusForbidden, "submission_limit_exceeded", "contest submission limit reached", nil)
	case errors.Is(err, teamModel.ErrScoreboardHidden):
		httpx.Fail(w, r, http.StatusForbidden, "scoreboard_hidden", "scoreboard is hidden until the contest ends", nil)
	case errors.Is(err, teamModel.ErrRankInsufficient):
		httpx.Fail(w, r, http.StatusForbidden, "rank_insufficient", "actor rank is insufficient for this member", nil)
	case errors.Is(err, teamModel.ErrForbidden):
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "permission denied", nil)
	default:
		httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "team operation failed", nil)
	}
}

func (s *Server) joinTeamByUUID(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		UUID        string `json:"uuid"`
		InviteToken string `json:"inviteToken"`
		Message     string `json:"message"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid join request", nil)
		return
	}
	teamID, err := uuid.Parse(strings.TrimSpace(input.UUID))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team uuid", nil)
		return
	}
	outcome, err := s.teamService.JoinByUUID(u.ID, teamID, input.InviteToken, input.Message)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, outcome)
}

// Contest records use owner, editor and effective post-contest viewer policy.
func (s *Server) contestSubmissions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest id", nil)
		return
	}
	if _, err := s.teamService.ContestAccess(u.ID, id, time.Now().UTC()); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	query := r.URL.Query()
	query.Set("contestId", id.String())
	query.Set("scope", "mine")
	query.Del("teamId")
	query.Del("subject")
	if query.Get("page") == "" {
		query.Set("page", "1")
	}
	r.URL.RawQuery = query.Encode()
	s.submissions(w, r)
}

func (s *Server) contestSubmit(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	var input submissionRequest
	if s.decodeSubmissionWithProgress(w, r, u.ID, uploadID, progress, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission payload", map[string]any{"reason": "format"})
		return
	}
	s.publishUploadPhase(r, u.ID, uploadID, progress, "saving", 1, 1, -1, 0)
	if input.TeamID != nil && *input.TeamID != uuid.Nil || input.OpenSource != nil && *input.OpenSource || input.Public != nil && *input.Public {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest submissions must be private personal submissions", nil)
		return
	}
	now := time.Now().UTC()
	target, ok := s.teamService.ContestProblemByLabel(contestID, input.ProblemLabel)
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest problem not found", nil)
		return
	}
	existing := 0
	for _, submission := range s.judgeService.ContestSubmissions(contestID) {
		if submission.UserID == u.ID && submission.ProblemSlug == target.ProblemSlug {
			existing++
		}
	}
	if _, _, err := s.teamService.ResolveSubmitTarget(u.ID, contestID, input.ProblemLabel, existing, now); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	var publisher judge.JobPublisher
	if s.redis != nil {
		publisher = func(ctx context.Context, job judge.Job) error {
			_, err := judge.PublishJob(ctx, s.redis, s.cfg.JudgeJobsStream, job)
			return err
		}
	}
	created, err := s.judgeService.Create(r.Context(), judge.SubmissionInput{
		Actor: u.ID, ContestID: contestID, ProblemSlug: target.ProblemSlug,
		Language: input.Language, Answers: input.Answers, SourceText: input.Source, PartnerSourceText: input.PartnerSource,
		DefaultOpen:    false,
		OpenSource:     input.OpenSource,
		Reason:         input.Reason,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	}, publisher)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, created)
}

// contestProblem serves the in-contest read of one linked problem: the
// reader-projected problem detail (statement + safe submission config).
// Authorization follows the contest rules — contest visibility, then a
// contestant registration (managers and platform admins bypass the window;
// contestants must be inside it).  Private problems stay invisible on every
// other read path; the projection never carries checker/interactor/harness
// code or asset references.
func (s *Server) contestProblem(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	contest, ok := s.teamService.Contest(contestID)
	if !ok || !s.teamService.CanViewContest(u.ID, contest) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest not found", nil)
		return
	}
	target, ok := s.teamService.ContestProblemByLabel(contestID, chi.URLParam(r, "problemLabel"))
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest problem not found", nil)
		return
	}
	access, err := s.teamService.ContestAccess(u.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	if !access.ReadProblems {
		if !contest.Running(time.Now().UTC()) {
			s.writeTeamError(w, r, teamModel.ErrContestNotRunning)
			return
		}
		s.writeTeamError(w, r, teamModel.ErrNotRegistered)
		return
	}
	if s.problemService.ExplicitlyDenied(u.ID, target.ProblemSlug) {
		httpx.Fail(w, r, 404, "not_found", "problem not found", nil)
		return
	}
	detail, err := s.problemService.SystemReaderProblem(uuid.Nil, target.ProblemSlug)
	if err != nil {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "problem not found", nil)
		return
	}
	// Contest statements carry no global statistics, solve history or editing rights.
	detail.Stats, detail.MyStatus, detail.Tags = nil, "", []string{}
	detail.Difficulty = 0
	detail.Permissions = &problem.ProblemPermissions{}
	detail.Revisions, detail.Grants = []problem.Revision{}, []problem.Grant{}
	if detail.CurrentRevision.TypeCode == "output_only" {
		if data, err := s.problemService.SystemLatestPublishedTestData(target.ProblemSlug); err == nil {
			detail.SubmissionFiles, _ = problem.OutputFiles(data)
		}
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"contestId": contestID, "label": target.Label, "points": target.Points,
		"maxSubmissions": target.MaxSubmissions, "problem": detail,
	})
}

func (s *Server) contestScoreboard(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	board, err := s.teamService.Scoreboard(u.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, board)
}

// teamIdentities adapts the judge IdentityStore to the team model: a team subject is a team member.
type teamIdentities struct {
	accounts interface {
		IsAdmin(id uuid.UUID) bool
		IsSiteOwner(id uuid.UUID) bool
		IsActiveUser(id uuid.UUID) bool
	}
	teams *teamModel.Service
}

func (i teamIdentities) IsAdmin(id uuid.UUID) bool { return i.accounts.IsAdmin(id) }
func (i teamIdentities) IsTeamMember(teamID, userID uuid.UUID) bool {
	return i.teams.IsMember(teamID, userID)
}

// problemIdentities resolves problem ACL identities and site-wide problem
// managers from the account and team services.
type problemIdentities struct {
	accounts interface {
		IsAdmin(id uuid.UUID) bool
		IsSiteOwner(id uuid.UUID) bool
		IsActiveUser(id uuid.UUID) bool
	}
	teams *teamModel.Service
}

func (i problemIdentities) IsSiteOwner(id uuid.UUID) bool { return i.accounts.IsSiteOwner(id) }
func (i problemIdentities) IsAdmin(id uuid.UUID) bool     { return i.accounts.IsAdmin(id) }
func (i problemIdentities) CanManageSiteResource(id uuid.UUID, permission teamModel.Permission) bool {
	return i.teams.CanManageSiteResource(id, permission)
}
func (i problemIdentities) TeamIDsForUser(userID uuid.UUID) []uuid.UUID {
	teams := i.teams.TeamsForUser(userID)
	out := make([]uuid.UUID, 0, len(teams))
	for _, team := range teams {
		out = append(out, team.ID)
	}
	return out
}

func (i problemIdentities) TeamRolesForUser(id uuid.UUID) map[uuid.UUID]teamModel.Role {
	roles, err := i.teams.MemberRoles(id)
	if err != nil {
		panic(err)
	}
	return roles
}

func (i problemIdentities) IsActiveUser(id uuid.UUID) bool { return i.accounts.IsActiveUser(id) }
