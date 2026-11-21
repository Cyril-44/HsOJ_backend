package api

import (
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func contestRuleDefault(format string, value *int, competitive int) int {
	if value != nil {
		return *value
	}
	if format == string(teamModel.FormatACM) || format == string(teamModel.FormatCF) {
		return competitive
	}
	return 0
}

// A contest manager cannot turn an unrelated private slug into an access grant.
func (s *Server) validateContestProblems(actor uuid.UUID, targets []teamModel.ContestProblem, existing []teamModel.ContestProblem) error {
	linked := map[string]bool{}
	for _, item := range existing {
		linked[item.ProblemSlug] = true
	}
	for _, item := range targets {
		slug := strings.ToLower(strings.TrimSpace(item.ProblemSlug))
		if linked[slug] {
			continue
		}
		detail, err := s.problemService.Problem(actor, slug)
		if err != nil {
			return teamModel.ErrForbidden
		}
		if s.problemService.Can(actor, slug, problem.PermissionManage) {
			continue
		}
		_, ok := problem.PublishedDetail(detail)
		if !ok {
			return teamModel.ErrInvalidInput
		}
		public := detail.AccessSummary != nil && detail.AccessSummary.Sitewide
		if !public {
			return teamModel.ErrForbidden
		}
	}
	return nil
}
