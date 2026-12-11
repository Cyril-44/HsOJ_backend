package judge

import (
	"context"
	"strings"

	"github.com/google/uuid"
)

const ContestBatchPageSize = 50

type BatchReadOptions struct {
	View     string
	Page     int
	PageSize int
	Snapshot *int64
	Sort     string
	Desc     bool
}

// Rank uses every contestant's total regardless of the selected sort column.
// Only programs for the requested contestants cross the database boundary.
func batchStandings(ctx context.Context, db contestBatchQueryer, id uuid.UUID, includeIDs bool, opts BatchReadOptions, total int) ([]ContestBatchEntryResult, error) {
	out := []ContestBatchEntryResult{}
	offset, ok := adminBatchPageOffset(max(1, opts.Page), ContestBatchPageSize, total)
	if !ok {
		return out, nil
	}
	direction := " ASC"
	if opts.Desc {
		direction = " DESC"
	}
	column := "place"
	switch {
	case opts.Sort == "total":
		column = "total"
	case opts.Sort == "contestant":
		column = "contestant COLLATE judge.contestant_name"
	case strings.HasPrefix(opts.Sort, "problem:"):
		column = "problem_score"
	}
	// Sort expressions contain only fixed SQL identifiers. The label is data.
	order := column + direction + " NULLS LAST, place, contestant COLLATE judge.contestant_name, contestant"
	rows, err := db.QueryContext(ctx, `WITH totals AS (
		SELECT contestant,round(sum(score)::numeric,2) total,max(score) FILTER (WHERE label=$2) problem_score
		FROM judge.contest_batch_entries WHERE batch_id=$1 GROUP BY contestant
	), ranked AS (SELECT *,rank() OVER(ORDER BY total DESC) place FROM totals),
	page AS MATERIALIZED (SELECT * FROM ranked ORDER BY `+order+` LIMIT $3 OFFSET $4),
	ordered AS (SELECT contestant,place,row_number() OVER(ORDER BY `+order+`) position FROM page)
	SELECT p.place,e.contestant,e.label,CASE WHEN $5 THEN e.submission_id END,e.status,e.verdict,e.score,e.max_score,e.finished_at
	FROM ordered p JOIN judge.contest_batch_entries e ON e.batch_id=$1 AND e.contestant=p.contestant ORDER BY p.position,e.label`,
		id, strings.TrimPrefix(opts.Sort, "problem:"), ContestBatchPageSize, offset, includeIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e ContestBatchEntryResult
		if err := rows.Scan(&e.Rank, &e.Contestant, &e.Label, &e.SubmissionID, &e.Status, &e.Verdict, &e.Score, &e.MaxScore, &e.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
