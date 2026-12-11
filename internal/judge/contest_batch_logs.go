package judge

import (
	"context"

	"github.com/google/uuid"
)

const DefaultBatchLogPageSize = 20

type ContestBatchLogPage struct {
	Page     int   `json:"page"`
	PageSize int   `json:"pageSize"`
	Total    int   `json:"total"`
	Snapshot int64 `json:"snapshot"`
}

// Skips and finished programs share a sequence. A snapshot pins the upper
// bound when the reader leaves the live first page.
func batchLogPage(ctx context.Context, db contestBatchQueryer, batchID uuid.UUID, opts BatchReadOptions, includeSubmissionIDs bool) ([]ContestBatchLog, *ContestBatchLogPage, error) {
	page := &ContestBatchLogPage{Page: opts.Page, PageSize: opts.PageSize}
	// Both selects run inside the caller's repeatable-read transaction.
	err := db.QueryRowContext(ctx, `WITH head AS MATERIALIZED (
		SELECT least($2::bigint, coalesce(greatest(
			(SELECT max(cursor) FROM judge.contest_batch_entries WHERE batch_id=$1 AND cursor IS NOT NULL),
			(SELECT max(cursor) FROM judge.contest_batch_skips WHERE batch_id=$1)
		),0)) AS snapshot)
		SELECT snapshot,
			(SELECT count(*) FROM judge.contest_batch_entries WHERE batch_id=$1 AND cursor<=snapshot) +
			(SELECT count(*) FROM judge.contest_batch_skips WHERE batch_id=$1 AND cursor<=snapshot) AS total
		FROM head`, batchID, opts.Snapshot).Scan(&page.Snapshot, &page.Total)
	if err != nil {
		return nil, nil, err
	}
	logs := []ContestBatchLog{}
	offset, ok := adminBatchPageOffset(page.Page, page.PageSize, page.Total)
	if !ok || offset >= page.Total {
		return logs, page, nil
	}
	// Select just the indexed positions before fetching paths, scores or child
	// links. Even the last page reads details for at most pageSize records.
	rows, err := db.QueryContext(ctx, `WITH page AS MATERIALIZED (
		SELECT cursor,is_skip FROM (
			(SELECT cursor,false AS is_skip FROM judge.contest_batch_entries
			 WHERE batch_id=$1 AND cursor<=$2 ORDER BY cursor DESC LIMIT ($3::bigint + $4::bigint))
			UNION ALL
			(SELECT cursor,true AS is_skip FROM judge.contest_batch_skips
			 WHERE batch_id=$1 AND cursor<=$2 ORDER BY cursor DESC LIMIT ($3::bigint + $4::bigint))
		) events ORDER BY cursor DESC LIMIT $3 OFFSET $4)
		SELECT p.cursor,CASE WHEN p.is_skip THEN 'skipped' ELSE 'result' END,
			coalesce(k.path,''),coalesce(k.reason,''),coalesce(e.contestant,''),coalesce(e.label,''),
			coalesce(e.verdict,'skipped'),coalesce(e.score,0),coalesce(e.max_score,0),
			coalesce(k.finished_at,e.finished_at),s.id
		FROM page p
		LEFT JOIN judge.contest_batch_skips k ON p.is_skip AND k.cursor=p.cursor AND k.batch_id=$1
		LEFT JOIN judge.contest_batch_entries e ON NOT p.is_skip AND e.cursor=p.cursor AND e.batch_id=$1
		LEFT JOIN judge.submissions s ON $5 AND s.parent_id='' AND s.id=e.submission_id::text AND s.deleted_at IS NULL
		ORDER BY p.cursor DESC`, batchID, page.Snapshot, page.PageSize, offset, includeSubmissionIDs)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var entry ContestBatchLog
		if err := rows.Scan(&entry.Cursor, &entry.Kind, &entry.Path, &entry.Reason, &entry.Contestant, &entry.Label, &entry.Verdict, &entry.Score, &entry.MaxScore, &entry.FinishedAt, &entry.SubmissionID); err != nil {
			return nil, nil, err
		}
		logs = append(logs, entry)
	}
	return logs, page, rows.Err()
}
