package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/contestarchive"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

const contestBatchMultipartLimit = contestarchive.MaxZIPBytes + (1 << 20)

// requireContestBatchTarget runs ahead of idempotency's bounded body read so
// callers without the current contest capability cannot upload a large body.
func (s *Server) requireContestBatchTarget(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, _ := s.auth.ContextUser(r.Context())
		contestID, ok := contestBatchPathID(w, r, "contestId")
		if !ok {
			return
		}
		if _, err := s.teamService.ContestBatchTarget(actor.ID, contestID, time.Now().UTC()); err != nil {
			s.writeContestBatchAccessError(w, r, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) contestBatches(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID, ok := contestBatchPathID(w, r, "contestId")
	if !ok {
		return
	}
	if _, err := s.teamService.ContestBatchTarget(actor.ID, contestID, time.Now().UTC()); err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	items, err := s.judgeService.ContestBatches(r.Context(), actor.ID, contestID)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) contestBatch(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID, ok := contestBatchPathID(w, r, "contestId")
	if !ok {
		return
	}
	batchID, ok := contestBatchPathID(w, r, "batchId")
	if !ok {
		return
	}
	if _, err := s.teamService.ContestBatchTarget(actor.ID, contestID, time.Now().UTC()); err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	after := int64(0)
	if raw := r.URL.Query().Get("after"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "after must be a non-negative cursor", nil)
			return
		}
		after = parsed
	}
	view, err := s.judgeService.ContestBatch(r.Context(), actor.ID, contestID, batchID, after)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) createContestBatch(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID, ok := contestBatchPathID(w, r, "contestId")
	if !ok {
		return
	}
	contest, err := s.teamService.ContestBatchTarget(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	access, err := s.teamService.ContestAccess(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	if !access.BatchTest {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "contest batch-test permission required", nil)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, contestBatchMultipartLimit)
	reader, err := r.MultipartReader()
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a ZIP archive in multipart field file", nil)
		return
	}
	var archive []byte
	seenFile := false
	for {
		part, nextErr := reader.NextPart()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest source upload", nil)
			return
		}
		if part.FormName() != "file" || seenFile {
			_ = part.Close()
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide exactly one file field", nil)
			return
		}
		seenFile = true
		archive, err = io.ReadAll(io.LimitReader(part, contestarchive.MaxZIPBytes+1))
		_ = part.Close()
		if err != nil || int64(len(archive)) > contestarchive.MaxZIPBytes {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest ZIP archive exceeds the 32 MiB limit", nil)
			return
		}
	}
	if !seenFile || len(archive) == 0 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a non-empty ZIP archive in multipart field file", nil)
		return
	}
	labelToProblem := make(map[string]string, len(contest.Problems))
	labels := make([]string, 0, len(contest.Problems))
	for _, item := range contest.Problems {
		labelToProblem[item.Label] = item.ProblemSlug
		labels = append(labels, item.Label)
	}
	sources, err := contestarchive.Parse(bytes.NewReader(archive), int64(len(archive)), labels)
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest source archive", nil)
		return
	}
	problems := make(map[string]problem.ProblemDetail, len(labelToProblem))
	testdata := make(map[string]problem.TestDataRevision, len(labelToProblem))
	for _, source := range sources {
		if _, exists := problems[source.Label]; exists {
			continue
		}
		if !access.Manage && s.problemService.ExplicitlyDenied(actor.ID, labelToProblem[source.Label]) {
			httpx.Fail(w, r, http.StatusForbidden, "forbidden", "problem permission denied", nil)
			return
		}
		problemSnapshot, testdataSnapshot, snapshotErr := s.problemService.SystemPublishedInputs(labelToProblem[source.Label])
		if snapshotErr != nil {
			if errors.Is(snapshotErr, problem.ErrNotFound) {
				snapshotErr = judge.ErrTestdataUnpublished
			}
			s.writeContestBatchError(w, r, snapshotErr)
			return
		}
		problems[source.Label] = problemSnapshot
		testdata[source.Label] = testdataSnapshot
	}
	resolved := make([]judge.ContestBatchSource, 0, len(sources))
	for _, source := range sources {
		resolved = append(resolved, judge.ContestBatchSource{
			Contestant: source.Contestant, Label: source.Label, Code: source.Code,
			Problem: problems[source.Label], Testdata: testdata[source.Label],
		})
	}
	configVersion := contest.ConfigRevision
	revalidate := func() error {
		current, gateErr := s.teamService.ContestBatchTarget(actor.ID, contestID, time.Now().UTC())
		if gateErr != nil {
			return gateErr
		}
		if current.ConfigRevision != configVersion || !sameContestProblemLabels(contest.Problems, current.Problems, sources) {
			return teamModel.ErrContestConfigConflict
		}
		currentAccess, accessErr := s.teamService.ContestAccess(actor.ID, contestID, time.Now().UTC())
		if accessErr != nil || !currentAccess.BatchTest {
			if accessErr != nil {
				return accessErr
			}
			return teamModel.ErrForbidden
		}
		if !currentAccess.Manage {
			checked := make(map[string]bool)
			for _, source := range sources {
				if checked[source.Label] {
					continue
				}
				checked[source.Label] = true
				if s.problemService.ExplicitlyDenied(actor.ID, labelToProblem[source.Label]) {
					return teamModel.ErrForbidden
				}
			}
		}
		return nil
	}
	view, err := s.judgeService.CreateContestBatch(r.Context(), actor.ID, contestID, resolved, revalidate)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, view)
}

func sameContestProblemLabels(before, after []teamModel.ContestProblem, sources []contestarchive.Source) bool {
	current := make(map[string]string, len(after))
	for _, item := range after {
		current[item.Label] = item.ProblemSlug
	}
	for _, source := range sources {
		var oldSlug string
		for _, item := range before {
			if item.Label == source.Label {
				oldSlug = item.ProblemSlug
				break
			}
		}
		if oldSlug == "" || current[source.Label] != oldSlug {
			return false
		}
	}
	return true
}

func contestBatchPathID(w http.ResponseWriter, r *http.Request, key string) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, key))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid "+key, nil)
		return uuid.Nil, false
	}
	return id, true
}

func (s *Server) writeContestBatchAccessError(w http.ResponseWriter, r *http.Request, err error) {
	s.writeContestBatchError(w, r, err)
}

func (s *Server) writeContestBatchError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, teamModel.ErrForbidden):
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "contest batch-test permission required", nil)
	case errors.Is(err, teamModel.ErrContestConfigConflict), errors.Is(err, judge.ErrContestBatchConflict):
		httpx.Fail(w, r, http.StatusConflict, "revision_conflict", "contest problems changed; reload and retry", nil)
	case errors.Is(err, judge.ErrContestBatchUnsupported):
		httpx.Fail(w, r, http.StatusBadRequest, "unsupported_contest_batch", "contest batch does not support one or more linked problems", nil)
	case errors.Is(err, judge.ErrUnsupportedLanguage):
		httpx.Fail(w, r, http.StatusBadRequest, "unsupported_language", "language not supported by this problem", nil)
	case errors.Is(err, judge.ErrInvalidSubmission):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest batch request", nil)
	case errors.Is(err, judge.ErrJudgeConfigInvalid):
		httpx.Fail(w, r, http.StatusBadRequest, "judge_config_invalid", "contest problem judge configuration is invalid", nil)
	case errors.Is(err, judge.ErrTestdataUnpublished):
		httpx.Fail(w, r, http.StatusBadRequest, "testdata_unpublished", "contest problem has no published test data", nil)
	case errors.Is(err, judge.ErrContestBatchLimit), errors.Is(err, judge.ErrContestBatchSourceLimit):
		httpx.Fail(w, r, http.StatusTooManyRequests, "rate_limited", "contest batch judging capacity is limited", nil)
	case errors.Is(err, teamModel.ErrContestNotFound), errors.Is(err, judge.ErrSubmissionNotFound), errors.Is(err, problem.ErrNotFound):
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest batch not found", nil)
	case errors.Is(err, judge.ErrSubmissionForbidden):
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "contest batch permission changed", nil)
	case errors.Is(err, judge.ErrJudgeUnavailable):
		httpx.Fail(w, r, http.StatusServiceUnavailable, "judge_unavailable", "judge queue is unavailable", nil)
	default:
		s.writeTeamError(w, r, err)
	}
}
