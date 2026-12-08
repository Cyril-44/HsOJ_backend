package team

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type ContestAccess struct {
	AssignPermissions bool `json:"assignPermissions"`
	Sitewide          bool `json:"sitewide"`
	Manage            bool `json:"manage"`
	ReadProblems      bool `json:"readProblems"`
	Submit            bool `json:"submit"`
	Scoreboard        bool `json:"scoreboard"`
	Registered        bool `json:"registered"`
	BatchTest         bool `json:"batchTest"`
	View              bool `json:"-"`
}

func (s *Service) ContestAccess(actor, id uuid.UUID, now time.Time) (ContestAccess, error) {
	if s.db != nil {
		var access ContestAccess
		err := s.runDatabase(id.String(), actor, false, "ContestAccess", "", func(rows *Service) error {
			var err error
			access, err = rows.ContestAccess(actor, id, now)
			return err
		})
		return access, err
	}
	c, ok := s.Contest(id)
	if !ok || c.DeletedAt != nil || !s.CanViewContest(actor, c) || !s.identities.IsActiveUser(actor) {
		return ContestAccess{}, ErrContestNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	decision := s.contestDecisionAtLocked(&c, actor, now)
	_, registered := s.participants[id][actor]
	ordinaryBatchTest := decision.BatchTest && (c.Format == FormatFullyOpen && !now.Before(c.StartsAt) || !now.Before(c.EndsAt))
	batchTest := decision.View && !decision.BatchTestDenied && (decision.Edit || ordinaryBatchTest)
	return ContestAccess{Manage: decision.Edit, AssignPermissions: decision.Assign, Sitewide: s.contestSitewideLocked(id), Registered: registered, BatchTest: batchTest, View: decision.View, ReadProblems: decision.Edit || decision.View && c.Running(now), Submit: c.Running(now) && decision.View, Scoreboard: decision.Edit || c.ScoreboardVisibility != ScoreboardHidden || !now.Before(c.EndsAt)}, nil
}

// ContestBatchReadTarget authorizes reading batch tests for contest managers
// and users with effective batch-test access. Editors retain read access even
// when an explicit batch_test deny prevents them from creating new batches.
func (s *Service) ContestBatchReadTarget(actor, id uuid.UUID, now time.Time) (Contest, ContestAccess, error) {
	if s.db != nil {
		var contest Contest
		var access ContestAccess
		err := s.runDatabase(id.String(), actor, false, "ContestBatchReadTarget", "", func(rows *Service) error {
			var err error
			contest, access, err = rows.ContestBatchReadTarget(actor, id, now)
			return err
		})
		return contest, access, err
	}
	c, ok := s.Contest(id)
	if !ok || c.DeletedAt != nil || !s.identities.IsActiveUser(actor) {
		return Contest{}, ContestAccess{}, ErrContestNotFound
	}
	access, err := s.ContestAccess(actor, id, now)
	if err != nil {
		return Contest{}, ContestAccess{}, ErrForbidden
	}
	if !access.Manage && !access.BatchTest {
		return Contest{}, ContestAccess{}, ErrForbidden
	}
	return c, access, nil
}

// CanReadContestBatch reports whether actor currently has read access to a
// contest batch (contest manager, or the batch owner with active batch-test access).
func (s *Service) CanReadContestBatch(actor, contestID, batchOwnerID uuid.UUID, now time.Time) bool {
	if actor == uuid.Nil || contestID == uuid.Nil {
		return false
	}
	_, access, err := s.ContestBatchReadTarget(actor, contestID, now)
	if err != nil {
		return false
	}
	return access.Manage || (access.BatchTest && actor == batchOwnerID)
}

// ContestBatchTarget is the authorization gate for creating a batch test.
// Call it again inside the durable job creation transaction so a
// revocation or contest update between upload and enqueue takes effect.
func (s *Service) ContestBatchTarget(actor, id uuid.UUID, now time.Time) (Contest, error) {
	if s.db != nil {
		var target Contest
		err := s.runDatabase(id.String(), actor, false, "ContestBatchTarget", "", func(rows *Service) error {
			var err error
			target, err = rows.ContestBatchTarget(actor, id, now)
			return err
		})
		return target, err
	}
	c, ok := s.Contest(id)
	if !ok || c.DeletedAt != nil || !s.identities.IsActiveUser(actor) {
		return Contest{}, ErrContestNotFound
	}
	access, err := s.ContestAccess(actor, id, now)
	if err != nil || !access.BatchTest {
		return Contest{}, ErrForbidden
	}
	return c, nil
}

// ContestSubmissionAccess is consumed by every judge-result read path.
// Ordinary contestants gain shared aggregate results after the contest ends;
// testcase detail remains an editor-only capability.
func (s *Service) ContestSubmissionAccess(actor, id uuid.UUID, now time.Time) (manage, results, shared, caseFiles, caseDetails bool) {
	access, err := s.ContestAccess(actor, id, now)
	c, ok := s.Contest(id)
	if err != nil || !ok {
		return false, false, false, false, false
	}
	ended := !now.Before(c.EndsAt)
	return access.Manage, access.Manage || c.Format != FormatCSP || ended,
		access.View && ended, access.Manage, access.Manage || access.View && !ended
}

type ContestPenaltyError struct{ Until time.Time }

func (e *ContestPenaltyError) Error() string {
	return fmt.Sprintf("submission locked until %s", e.Until.Format(time.RFC3339))
}

// CheckContestSubmission is read-only, so judge creation can recheck it inside
// its serialized transaction without acquiring a second business write lock.
func (s *Service) CheckContestSubmission(actor, id uuid.UUID, slug string, now time.Time) error {
	if s.db != nil {
		return s.runDatabase(id.String(), actor, false, "CheckContestSubmission", "", func(rows *Service) error {
			return rows.CheckContestSubmission(actor, id, slug, now)
		})
	}
	access, err := s.ContestAccess(actor, id, now)
	if err != nil {
		return err
	}
	c, _ := s.Contest(id)
	if !c.Running(now) {
		return ErrContestNotRunning
	}
	if !access.Submit {
		return ErrNotRegistered
	}
	var target *ContestProblem
	for i := range c.Problems {
		if c.Problems[i].ProblemSlug == slug {
			target = &c.Problems[i]
			break
		}
	}
	if target == nil {
		return ErrContestNotFound
	}
	cap := c.MaxSubmissionsPerProblem
	if target.MaxSubmissions > 0 && (cap == 0 || target.MaxSubmissions < cap) {
		cap = target.MaxSubmissions
	}
	s.mu.RLock()
	feed := s.contestSubmissionsLocked(id)
	s.mu.RUnlock()
	count := 0
	var until time.Time
	for _, item := range feed {
		if item.UserID != actor || item.ProblemSlug != slug {
			continue
		}
		count++
		if c.PenaltyMode == "submission_lock" && c.PenaltyMinutes > 0 && penalizedContestSubmission(item) {
			finished := item.CreatedAt
			if item.FinishedAt != nil {
				finished = *item.FinishedAt
			}
			end := finished.Add(time.Duration(c.PenaltyMinutes) * time.Minute)
			if end.After(until) {
				until = end
			}
		}
	}
	if cap > 0 && count >= cap {
		return ErrSubmissionLimit
	}
	if now.Before(until) {
		return &ContestPenaltyError{Until: until}
	}
	return nil
}

func penalizedContestSubmission(item ContestSubmission) bool {
	code := strings.ToLower(item.VerdictCode)
	if code == "" {
		code = strings.ToLower(item.Verdict)
	}
	switch code {
	case "wrong_answer", "time_limit", "time_limit_exceeded", "memory_limit", "memory_limit_exceeded", "runtime_error", "output_limit_exceeded":
		return true
	}
	return false
}
