package api

import (
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/problem"
)

func contestRuleDefault(format string, value *int, competitive int) int {
	if value != nil {
		return *value
	}
	if format == string(domain.FormatACM) || format == string(domain.FormatCF) {
		return competitive
	}
	return 0
}

// A contest manager cannot turn an unrelated private slug into an access grant.
func (s *Server) validateContestProblems(actor uuid.UUID, targets []domain.ContestProblem, existing []domain.ContestProblem) error {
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
			return domain.ErrForbidden
		}
		if s.problemService.Can(actor, slug, problem.PermissionEdit) {
			continue
		}
		published, ok := problem.PublishedDetail(detail)
		if !ok {
			return domain.ErrInvalidInput
		}
		public := published.CurrentRevision.Visibility == problem.VisibilityPublic && (detail.DomainID == uuid.Nil || detail.IsGloballyExposed)
		if !public {
			return domain.ErrForbidden
		}
	}
	return nil
}
