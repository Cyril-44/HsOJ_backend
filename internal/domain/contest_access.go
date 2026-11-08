package domain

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
	decision := s.contestDecisionLocked(&c, actor)
	_, registered := s.participants[id][actor]
	return ContestAccess{Manage: decision.Edit, AssignPermissions: decision.Assign, Sitewide: s.contestSitewideLocked(id), Registered: registered, View: decision.View, ReadProblems: decision.Edit || decision.View && c.Running(now), Submit: c.Running(now) && decision.View, Scoreboard: decision.Edit || c.ScoreboardVisibility != ScoreboardHidden || !now.Before(c.EndsAt)}, nil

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
