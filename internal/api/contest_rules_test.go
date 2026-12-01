package api

import (
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func contestProblemIDs(t *testing.T, s *Server, actor uuid.UUID, slugs ...string) map[string]uuid.UUID {
	t.Helper()
	ids := make(map[string]uuid.UUID, len(slugs))
	for _, slug := range slugs {
		detail, err := s.problemService.Problem(actor, slug)
		if err != nil {
			t.Fatalf("load contest problem %s: %v", slug, err)
		}
		ids[slug] = detail.ID
	}
	return ids
}

func TestValidateContestProblemsReturnsOnlyNewStableIDs(t *testing.T) {
	s := fixServer(t)
	owner, _ := fixUser(t, s, "contest-rule-id@example.com")
	if _, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		Slug: "contest-rule-id", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Task"}}, TypeCode: "traditional",
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}
	detail, err := s.problemService.Problem(owner, "contest-rule-id")
	if err != nil {
		t.Fatal(err)
	}
	targets := []teamModel.ContestProblem{{Label: "A", ProblemSlug: "contest-rule-id"}}
	ids, err := s.validateContestProblems(owner, targets, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ids["contest-rule-id"] != detail.ID || len(ids) != 1 {
		t.Fatalf("expected slug to bind to problem ID %s, got %#v", detail.ID, ids)
	}
	ids, err = s.validateContestProblems(owner, targets, targets)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("existing linked slot should not need a new ID expectation: %#v", ids)
	}
}
