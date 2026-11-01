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
	"hsoj/internal/audit"
	"hsoj/internal/domain"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
)

// contestProblemStore keeps ordinary reads unchanged and provides explicitly
// scoped inputs for authorized contest submissions.
type contestProblemStore struct {
	judge.ProblemStore
	system  systemProblemStore
	domains *domain.Service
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
	if err := s.domains.CheckContestSubmission(actor, contestID, slug, time.Now().UTC()); err != nil {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, err
	}
	if s.system.ExplicitlyDenied(actor, slug) {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, domain.ErrForbidden
	}
	return s.system.SystemPublishedInputs(slug)
}

// contestSubmissionSource adapts the judge feed to the scoreboard source.
type contestSubmissionSource struct {
	judge *judge.Service
	tx    *sql.Tx
}

func (s contestSubmissionSource) WithTransaction(tx *sql.Tx) domain.SubmissionSource {
	s.tx = tx
	return s
}

func (s contestSubmissionSource) ContestSubmissions(contestID uuid.UUID) []domain.ContestSubmission {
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
	out := make([]domain.ContestSubmission, 0, len(items))
	for _, item := range items {
		out = append(out, domain.ContestSubmission{
			ID: item.ID, UserID: item.UserID, ProblemSlug: item.ProblemSlug,
			CreatedAt: item.CreatedAt, Status: string(item.Status),
			Verdict: item.Verdict, VerdictCode: item.VerdictCode, Score: item.Score, FinishedAt: item.FinishedAt, TotalTimeMS: item.TotalTimeMS,
		})
	}
	return out
}

// parseDomainID accepts a UUID plus the `0` alias for the global root
// domain.
func parseDomainID(raw string) (uuid.UUID, error) {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" || raw == "0" || raw == uuid.Nil.String() {
		return domain.GlobalDomainID, nil
	}
	return uuid.Parse(raw)
}

func (s *Server) writeDomainError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, domain.ErrContestACLConflict) {
		httpx.Fail(w, r, 409, "revision_conflict", "contest authorization changed; reload and retry", nil)
		return
	}
	if errors.Is(err, domain.ErrContestInvitation) {
		httpx.Fail(w, r, 404, "invitation_unavailable", "invitation is expired, disabled or unavailable", nil)
		return
	}
	if errors.Is(err, domain.ErrInvitationPassword) {
		httpx.Fail(w, r, 403, "invitation_password_invalid", "invitation password is incorrect", nil)
		return
	}
	if errors.Is(err, domain.ErrInvitationRate) {
		httpx.Fail(w, r, 429, "rate_limited", "too many invitation attempts; retry later", nil)
		return
	}
	var rankErr *domain.RankError
	var penaltyErr *domain.ContestPenaltyError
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
	case errors.Is(err, domain.ErrInvalidInput):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domain request", nil)
	case errors.Is(err, domain.ErrConflictingMasks):
		httpx.Fail(w, r, http.StatusBadRequest, "conflicting_masks", "allow, deny and clear permissions must be disjoint", nil)
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrContestNotFound):
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "domain resource not found", nil)
	case errors.Is(err, domain.ErrBlacklisted):
		httpx.Fail(w, r, http.StatusForbidden, "domain_blacklisted", "user is permanently blacklisted in this domain", nil)
	case errors.Is(err, domain.ErrJoinClosed):
		httpx.Fail(w, r, http.StatusForbidden, "join_closed", "team does not accept joins", nil)
	case errors.Is(err, domain.ErrNotRegistered):
		httpx.Fail(w, r, http.StatusConflict, "not_registered", "contest registration is required", nil)
	case errors.Is(err, domain.ErrAlreadyRegistered):
		httpx.Fail(w, r, http.StatusConflict, "already_registered", "already registered for this contest", nil)
	case errors.Is(err, domain.ErrOwnerTransferOnly):
		httpx.Fail(w, r, http.StatusForbidden, "owner_immovable", "the team owner cannot be removed; transfer ownership first", nil)
	case errors.Is(err, domain.ErrPromotionRequiresSuperAdmin):
		httpx.Fail(w, r, http.StatusForbidden, "promotion_requires_super_admin", "promoting to admin requires a super admin or owner", nil)
	case errors.Is(err, domain.ErrContestNotRunning):
		httpx.Fail(w, r, http.StatusForbidden, "contest_not_running", "contest is not running", nil)
	case errors.Is(err, domain.ErrSubmissionLimit):
		httpx.Fail(w, r, http.StatusForbidden, "submission_limit_exceeded", "contest submission limit reached", nil)
	case errors.Is(err, domain.ErrScoreboardHidden):
		httpx.Fail(w, r, http.StatusForbidden, "scoreboard_hidden", "scoreboard is hidden until the contest ends", nil)
	case errors.Is(err, domain.ErrRankInsufficient):
		httpx.Fail(w, r, http.StatusForbidden, "rank_insufficient", "actor rank is insufficient for this member", nil)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "permission denied", nil)
	default:
		httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "domain operation failed", nil)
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
	outcome, err := s.domainService.JoinByUUID(u.ID, teamID, input.InviteToken, input.Message)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.auditLog.Record(audit.SourceTeam, "team_join", u.ID, "domain", teamID.String(), "join team", input.Message, map[string]any{"outcome": outcome})
	httpx.Write(w, r, http.StatusOK, outcome)
}

func (s *Server) batchPermissions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	domainID, err := parseDomainID(chi.URLParam(r, "domainId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domain id", nil)
		return
	}
	var input struct {
		Scope   string `json:"scope"`
		Updates []struct {
			UserID uuid.UUID `json:"userId"`
			Allow  []string  `json:"allow"`
			Deny   []string  `json:"deny"`
			Clear  []string  `json:"clear"`
		} `json:"updates"`
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid batch permission request", nil)
		return
	}
	// Sparse payloads are valid: only userId is required per entry and the
	// allow/deny/clear lists are all optional; scope defaults to "domain".
	if input.Scope == "" {
		input.Scope = "domain"
	}
	updates := make([]domain.BatchPermissionUpdate, 0, len(input.Updates))
	for _, item := range input.Updates {
		updates = append(updates, domain.BatchPermissionUpdate{
			UserID: item.UserID, Allow: item.Allow, Deny: item.Deny, Clear: item.Clear,
		})
	}
	views, err := s.domainService.BatchUpdatePermissions(u.ID, domainID, input.Scope, updates, input.Reason)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.auditLog.Record(audit.SourcePermissions, "permissions_update", u.ID, "domain", domainID.String(),
		"修改用户权限覆盖", input.Reason, map[string]any{
			"count":  len(views),
			"scope":  input.Scope,
			"domain": domainID.String(),
		})
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": views})
}

// Contest records retain the normal owner/manager visibility and result policy.
func (s *Server) contestSubmissions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest id", nil)
		return
	}
	if _, err := s.domainService.ContestAccess(u.ID, id, time.Now().UTC()); err != nil {
		s.writeDomainError(w, r, err)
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
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	var input submissionRequest
	if decodeSubmission(w, r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission payload", map[string]any{"reason": "format"})
		return
	}
	if input.TeamID != nil && *input.TeamID != uuid.Nil || input.OpenSource != nil && *input.OpenSource || input.Public != nil && *input.Public {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest submissions must be private personal submissions", nil)
		return
	}
	now := time.Now().UTC()
	target, ok := s.domainService.ContestProblemByLabel(contestID, input.ProblemLabel)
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
	if _, _, err := s.domainService.ResolveSubmitTarget(u.ID, contestID, input.ProblemLabel, existing, now); err != nil {
		s.writeDomainError(w, r, err)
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
	contest, ok := s.domainService.Contest(contestID)
	if !ok || !s.domainService.CanViewContest(u.ID, contest) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest not found", nil)
		return
	}
	target, ok := s.domainService.ContestProblemByLabel(contestID, chi.URLParam(r, "problemLabel"))
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest problem not found", nil)
		return
	}
	access, err := s.domainService.ContestAccess(u.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	if !access.ReadProblems {
		if !contest.Running(time.Now().UTC()) {
			s.writeDomainError(w, r, domain.ErrContestNotRunning)
			return
		}
		s.writeDomainError(w, r, domain.ErrNotRegistered)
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
	domainID, err := parseDomainID(chi.URLParam(r, "domainId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domain id", nil)
		return
	}
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	board, err := s.domainService.Scoreboard(u.ID, domainID, contestID, time.Now().UTC())
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, board)
}

// domainIdentities adapts the judge IdentityStore to the unified domain
// model: a team subject is a team domain member.
type domainIdentities struct {
	accounts interface {
		IsAdmin(id uuid.UUID) bool
		IsActiveUser(id uuid.UUID) bool
	}
	domains *domain.Service
}

func (i domainIdentities) IsAdmin(id uuid.UUID) bool { return i.accounts.IsAdmin(id) }
func (i domainIdentities) IsTeamMember(teamID, userID uuid.UUID) bool {
	return i.domains.IsMember(teamID, userID)
}

// problemIdentities resolves problem-grant identities: admins from the auth
// directory, team subjects from the unified domain membership.
type problemIdentities struct {
	accounts interface {
		IsAdmin(id uuid.UUID) bool
		IsActiveUser(id uuid.UUID) bool
	}
	domains *domain.Service
}

func (i problemIdentities) IsAdmin(id uuid.UUID) bool { return i.accounts.IsAdmin(id) }
func (i problemIdentities) TeamIDsForUser(userID uuid.UUID) []uuid.UUID {
	teams := i.domains.TeamsForUser(userID)
	out := make([]uuid.UUID, 0, len(teams))
	for _, team := range teams {
		out = append(out, team.ID)
	}
	return out
}

func (i problemIdentities) DomainRolesForUser(id uuid.UUID) map[uuid.UUID]domain.Role {
	roles, err := i.domains.MemberRoles(id)
	if err != nil {
		panic(err)
	}
	return roles
}

func (i problemIdentities) IsActiveUser(id uuid.UUID) bool { return i.accounts.IsActiveUser(id) }
