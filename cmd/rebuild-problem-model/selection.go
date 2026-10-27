package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// A bank-only conversion retains accounts, sessions, files and other business
// records. Refuse retained records that would point at an omitted problem;
// never silently discard their submissions or rewrite a contest's problem list.
func validateSelectedDependencies(ctx context.Context, src pgx.Tx, model *legacyModel) error {
	if len(model.Problems) == 0 {
		return fmt.Errorf("the selected bank contains no problems")
	}
	slugs := []string{}
	for _, p := range model.Problems {
		slugs = append(slugs, p.Problem.Slug)
	}
	for _, table := range []string{"judge.submissions", "judge.idempotency", "translate.tasks", "domain.contests"} {
		var blocked bool
		if err := src.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+qualified(table).Sanitize()+` r CROSS JOIN LATERAL jsonb_path_query(r.data,'$.**.problemSlug') ref WHERE COALESCE(ref#>>'{}','')<>'' AND NOT lower(ref#>>'{}')=ANY($1::text[]))`, slugs).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			return fmt.Errorf("retained %s records reference a problem outside the selected bank", table)
		}
	}
	for _, query := range []string{
		`SELECT EXISTS(SELECT 1 FROM storage.problem_file_revisions WHERE NOT problem_slug=ANY($1::text[]))`,
		`SELECT EXISTS(SELECT 1 FROM storage.files WHERE category IN ('testdata','problem_file') AND problem_slug<>'' AND NOT problem_slug=ANY($1::text[]))`,
	} {
		var blocked bool
		if err := src.QueryRow(ctx, query, slugs).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			return fmt.Errorf("retained problem file records reference a problem outside the selected bank")
		}
	}
	return nil
}
