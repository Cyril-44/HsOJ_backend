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
func (s *Server) validateContestProblems(actor uuid.UUID, targets []teamModel.ContestProblem, existing []teamModel.ContestProblem) (map[string]uuid.UUID, error) {
	linked := map[string]bool{}
	for _, item := range existing {
		linked[strings.ToLower(strings.TrimSpace(item.ProblemSlug))] = true
	}
	ids := map[string]uuid.UUID{}
	for _, item := range targets {
		slug := strings.ToLower(strings.TrimSpace(item.ProblemSlug))
		if linked[slug] {
			continue
		}
		detail, err := s.problemService.Problem(actor, slug)
		if err != nil {
			return nil, teamModel.ErrForbidden
		}
		ids[slug] = detail.ID
		if s.problemService.Can(actor, slug, problem.PermissionManage) {
			continue
		}
		_, ok := problem.PublishedDetail(detail)
		if !ok {
			return nil, teamModel.ErrInvalidInput
		}
		public := detail.AccessSummary != nil && detail.AccessSummary.Sitewide
		if !public {
			return nil, teamModel.ErrForbidden
		}
	}
	return ids, nil
}
