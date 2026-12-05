package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func (s *Server) listVirtualParticipations(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	onlyActive := true
	switch strings.TrimSpace(r.URL.Query().Get("status")) {
	case "", "active":
		onlyActive = true
	case "all":
		onlyActive = false
	default:
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "status must be active or all", nil)
		return
	}
	contestID := uuid.Nil
	if rawContest := strings.TrimSpace(r.URL.Query().Get("contestId")); rawContest != "" {
		parsed, err := uuid.Parse(rawContest)
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contestId", nil)
			return
		}
		contestID = parsed
	}
	items, err := s.teamService.ListVirtualParticipations(u.ID, contestID, onlyActive, time.Now().UTC())
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) createContestVirtual(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	var input struct {
		StartsAt *time.Time `json:"startsAt"`
	}
	if err := decode(r, &input); err != nil && !errors.Is(err, io.EOF) {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid virtual contest payload", nil)
		return
	}
	view, err := s.teamService.CreateVirtualParticipation(u.ID, contestID, input.StartsAt, time.Now().UTC())
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, view)
}

func (s *Server) getContestVirtual(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, virtualID, ok := parseContestVirtualIDs(w, r)
	if !ok {
		return
	}
	now := time.Now().UTC()
	view, contest, err := s.teamService.GetVirtualParticipation(u.ID, contestID, virtualID, now)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	contestPayload := contest
	if view.Status == teamModel.VirtualStatusUpcoming {
		contestPayload.Problems = nil
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"virtual": view,
		"contest": contestPayload,
	})
}

func (s *Server) updateContestVirtual(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, virtualID, ok := parseContestVirtualIDs(w, r)
	if !ok {
		return
	}
	var input struct {
		StartsAt *time.Time `json:"startsAt"`
		Cancel   bool       `json:"cancel"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid virtual contest update", nil)
		return
	}
	view, err := s.teamService.UpdateVirtualParticipation(u.ID, contestID, virtualID, input.StartsAt, input.Cancel, time.Now().UTC())
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) contestVirtualProblem(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, virtualID, ok := parseContestVirtualIDs(w, r)
	if !ok {
		return
	}
	target, _, _, err := s.teamService.CheckVirtualProblemRead(u.ID, contestID, virtualID, chi.URLParam(r, "problemLabel"), time.Now().UTC())
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	if s.problemService.ExplicitlyDenied(u.ID, target.ProblemSlug) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "problem not found", nil)
		return
	}
	detail, err := s.problemService.SystemReaderProblem(uuid.Nil, target.ProblemSlug)
	if err != nil {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "problem not found", nil)
		return
	}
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
		"contestId": contestID,
		"virtualId": virtualID,
		"label":     target.Label,
		"points":    target.Points,
		"problem":   detail,
	})
}

func (s *Server) contestVirtualSubmit(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	contestID, virtualID, ok := parseContestVirtualIDs(w, r)
	if !ok {
		return
	}
	var input submissionRequest
	if s.decodeSubmissionWithProgress(w, r, u.ID, uploadID, progress, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission payload", map[string]any{"reason": "format"})
		return
	}
	s.publishUploadPhase(r, u.ID, uploadID, progress, "saving", 1, 1, -1, 0)
	if input.TeamID != nil && *input.TeamID != uuid.Nil || input.OpenSource != nil && *input.OpenSource || input.Public != nil && *input.Public {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "virtual contest submissions must be private personal submissions", nil)
		return
	}
	now := time.Now().UTC()
	target, ok := s.teamService.ContestProblemByLabel(contestID, input.ProblemLabel)
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest problem not found", nil)
		return
	}
	existing := 0
	for _, submission := range s.judgeService.VirtualContestSubmissions(contestID, virtualID) {
		if submission.UserID == u.ID && submission.ProblemSlug == target.ProblemSlug {
			existing++
		}
	}
	if _, _, _, err := s.teamService.ResolveVirtualSubmitTarget(u.ID, contestID, virtualID, input.ProblemLabel, existing, now); err != nil {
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
		Actor:                  u.ID,
		ContestID:              contestID,
		VirtualParticipationID: virtualID,
		ProblemSlug:            target.ProblemSlug,
		Language:               input.Language,
		Answers:                input.Answers,
		SourceText:             input.Source,
		PartnerSourceText:      input.PartnerSource,
		DefaultOpen:            false,
		OpenSource:             input.OpenSource,
		Reason:                 input.Reason,
		IdempotencyKey:         r.Header.Get("Idempotency-Key"),
	}, publisher)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, created)
}

func (s *Server) contestVirtualSubmissions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, virtualID, ok := parseContestVirtualIDs(w, r)
	if !ok {
		return
	}
	if _, _, err := s.teamService.GetVirtualParticipation(u.ID, contestID, virtualID, time.Now().UTC()); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	query := r.URL.Query()
	query.Set("contestId", contestID.String())
	query.Set("virtualId", virtualID.String())
	query.Set("scope", "mine")
	query.Del("teamId")
	query.Del("subject")
	if query.Get("page") == "" {
		query.Set("page", "1")
	}
	if p, err := strconv.Atoi(query.Get("page")); err != nil || p < 1 {
		query.Set("page", "1")
	}
	r.URL.RawQuery = query.Encode()
	s.submissions(w, r)
}

func (s *Server) contestVirtualScoreboard(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, virtualID, ok := parseContestVirtualIDs(w, r)
	if !ok {
		return
	}
	board, err := s.teamService.VirtualScoreboard(u.ID, contestID, virtualID, time.Now().UTC())
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, board)
}

func parseContestVirtualIDs(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return uuid.Nil, uuid.Nil, false
	}
	virtualID, err := uuid.Parse(chi.URLParam(r, "virtualId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid virtual id", nil)
		return uuid.Nil, uuid.Nil, false
	}
	return contestID, virtualID, true
}
