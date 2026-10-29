package domain

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type ContestAccess struct {
	Manage       bool `json:"manage"`
	ReadProblems bool `json:"readProblems"`
	Submit       bool `json:"submit"`
	Scoreboard   bool `json:"scoreboard"`
	Registered   bool `json:"registered"`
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
	eligible := c.Participation == ParticipationOpen
	if c.Participation == ParticipationDomainMembers {
		eligible = s.Authorized(actor, c.DomainID, PermContestParticipate)
		if c.DomainID == GlobalDomainID {
			eligible = s.AllowedByDefault(actor, c.DomainID, PermContestParticipate)
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, banned := s.blacklists[c.DomainID][actor]; banned {
		return ContestAccess{}, ErrForbidden
	}
	role, registered := s.participants[id][actor]
	manage := s.isContestManagerLocked(&c, actor)
	eligible = (eligible || registered && role != ParticipantObserver) && role != ParticipantObserver
	return ContestAccess{
		Manage: manage, Registered: registered,
		ReadProblems: manage || eligible && c.Running(now),
		Submit:       c.Running(now) && (manage || eligible && (registered || c.Participation == ParticipationOpen)),
		Scoreboard:   !c.HideScoreboard && (c.Format != FormatCSP || !now.Before(c.EndsAt)) && (manage || c.ScoreboardVisibility != ScoreboardHidden || !now.Before(c.EndsAt)),
	}, nil
}

// ContestSubmissionAccess is consumed by every judge-result read path.
// A contest's testcase files stay private even after the scoreboard opens.
func (s *Service) ContestSubmissionAccess(actor, id uuid.UUID, now time.Time) (manage, results, shared bool) {
	access, err := s.ContestAccess(actor, id, now)
	c, ok := s.Contest(id)
	if err != nil || !ok {
		return false, false, false
	}
	return access.Manage, c.Format != FormatCSP || !now.Before(c.EndsAt),
		!c.HideScoreboard && c.Visibility == VisibilityGlobal && (!now.Before(c.EndsAt) || c.Format == FormatFullyOpen && c.ScoreboardVisibility == ScoreboardLive)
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
