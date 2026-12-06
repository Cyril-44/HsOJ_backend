package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	adminBatchDefaultPageSize = 50
	adminBatchMaxPageSize     = 100
)

type AdminContestBatchSummary struct {
	ID               uuid.UUID `json:"id"`
	ContestID        uuid.UUID `json:"contestId"`
	ContestTitle     string    `json:"contestTitle"`
	OwnerID          uuid.UUID `json:"ownerId"`
	OwnerName        string    `json:"ownerName"`
	CreatedAt        time.Time `json:"createdAt"`
	Status           string    `json:"status"`
	TotalContestants int       `json:"totalContestants"`
	TotalSolutions   int       `json:"totalSolutions"`
	TotalProblems    int       `json:"totalProblems"`
	SkippedCount     int       `json:"skippedCount"`
}

type AdminContestBatchProgram struct {
	Label        string     `json:"label"`
	SubmissionID *uuid.UUID `json:"submissionId,omitempty"`
	Status       string     `json:"status"`
	Verdict      string     `json:"verdict"`
	Score        float64    `json:"score"`
	MaxScore     float64    `json:"maxScore"`
}

type AdminContestBatchContestant struct {
	Name     string                     `json:"name"`
	Programs []AdminContestBatchProgram `json:"programs"`
}

type AdminContestBatchDetail struct {
	Batch         AdminContestBatchSummary      `json:"batch"`
	ProblemLabels []string                      `json:"problemLabels"`
	Contestants   []AdminContestBatchContestant `json:"contestants"`
	Total         int                           `json:"total"`
	Page          int                           `json:"page"`
	PageSize      int                           `json:"pageSize"`
}

func normalizeAdminBatchPage(page, pageSize int) (int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = adminBatchDefaultPageSize
	}
	if pageSize > adminBatchMaxPageSize {
		pageSize = adminBatchMaxPageSize
	}
	return page, pageSize
}

func adminBatchPageOffset(page, pageSize, total int) (int, bool) {
	if page < 1 || pageSize < 1 || total <= 0 || page-1 > total/pageSize {
		return 0, false
	}
	return (page - 1) * pageSize, true
}

// AdminContestBatches is deliberately gated here as well as at the HTTP layer.
func (s *Service) AdminContestBatches(ctx context.Context, actor uuid.UUID, q, status, user string, createdFrom, createdBefore *time.Time, page, pageSize int) ([]AdminContestBatchSummary, int, error) {
	if s.db == nil || actor == uuid.Nil || s.identities == nil || !s.identities.IsAdmin(actor) {
		return nil, 0, ErrSubmissionForbidden
	}
	page, pageSize = normalizeAdminBatchPage(page, pageSize)
	q, status, user = strings.TrimSpace(q), strings.TrimSpace(status), strings.TrimSpace(user)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	userID := ""
	if parsed, err := uuid.Parse(user); err == nil {
		userID = parsed.String()
	}
	const filters = `WHERE ($1='' OR b.id::text ILIKE '%'||$1||'%' OR COALESCE(c.data->>'name','') ILIKE '%'||$1||'%')
 AND ($2='' OR b.status=$2)
	AND ($4='' OR u.id::text=$3 OR u.display_name ILIKE '%'||$4||'%')
	AND ($5::timestamptz IS NULL OR b.created_at >= $5)
	AND ($6::timestamptz IS NULL OR b.created_at < $6)`
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM judge.contest_batches b JOIN contest.contests c ON c.id=b.contest_id JOIN auth.users u ON u.id=b.owner_id `+filters, q, status, userID, user, createdFrom, createdBefore).Scan(&total); err != nil {
		return nil, 0, err
	}
	offset, hasPage := adminBatchPageOffset(page, pageSize, total)
	if !hasPage {
		if err := tx.Commit(); err != nil {
			return nil, 0, err
		}
		return []AdminContestBatchSummary{}, total, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.id,b.contest_id::uuid,COALESCE(c.data->>'name',''),b.owner_id,u.display_name,b.created_at,b.status,b.total_contestants,b.total_solutions,b.total_problems,b.skipped_count
 FROM judge.contest_batches b JOIN contest.contests c ON c.id=b.contest_id JOIN auth.users u ON u.id=b.owner_id `+filters+`
	ORDER BY b.created_at DESC,b.id DESC LIMIT $7 OFFSET $8`, q, status, userID, user, createdFrom, createdBefore, pageSize, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := make([]AdminContestBatchSummary, 0, pageSize)
	for rows.Next() {
		var item AdminContestBatchSummary
		if err := rows.Scan(&item.ID, &item.ContestID, &item.ContestTitle, &item.OwnerID, &item.OwnerName, &item.CreatedAt, &item.Status, &item.TotalContestants, &item.TotalSolutions, &item.TotalProblems, &item.SkippedCount); err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func (s *Service) AdminContestBatch(ctx context.Context, actor, batchID uuid.UUID, page, pageSize int) (AdminContestBatchDetail, error) {
	if s.db == nil || actor == uuid.Nil || batchID == uuid.Nil || s.identities == nil || !s.identities.IsAdmin(actor) {
		return AdminContestBatchDetail{}, ErrSubmissionForbidden
	}
	page, pageSize = normalizeAdminBatchPage(page, pageSize)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return AdminContestBatchDetail{}, err
	}
	defer tx.Rollback()
	out := AdminContestBatchDetail{ProblemLabels: []string{}, Contestants: []AdminContestBatchContestant{}}
	var labelsRaw []byte
	err = tx.QueryRowContext(ctx, `SELECT b.id,b.contest_id::uuid,COALESCE(c.data->>'name',''),b.owner_id,u.display_name,b.created_at,b.status,b.total_contestants,b.total_solutions,b.total_problems,b.skipped_count,b.problem_labels
 FROM judge.contest_batches b JOIN contest.contests c ON c.id=b.contest_id JOIN auth.users u ON u.id=b.owner_id WHERE b.id=$1`, batchID).Scan(&out.Batch.ID, &out.Batch.ContestID, &out.Batch.ContestTitle, &out.Batch.OwnerID, &out.Batch.OwnerName, &out.Batch.CreatedAt, &out.Batch.Status, &out.Batch.TotalContestants, &out.Batch.TotalSolutions, &out.Batch.TotalProblems, &out.Batch.SkippedCount, &labelsRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return AdminContestBatchDetail{}, ErrSubmissionNotFound
	}
	if err != nil {
		return AdminContestBatchDetail{}, err
	}
	if len(labelsRaw) > 0 {
		if err = json.Unmarshal(labelsRaw, &out.ProblemLabels); err != nil {
			return AdminContestBatchDetail{}, err
		}
	}
	if out.ProblemLabels == nil {
		out.ProblemLabels = []string{}
	}
	if len(out.ProblemLabels) == 0 {
		rows, e := tx.QueryContext(ctx, `SELECT DISTINCT label FROM judge.contest_batch_entries WHERE batch_id=$1 ORDER BY label`, batchID)
		if e != nil {
			return AdminContestBatchDetail{}, e
		}
		for rows.Next() {
			var label string
			if e = rows.Scan(&label); e != nil {
				rows.Close()
				return AdminContestBatchDetail{}, e
			}
			out.ProblemLabels = append(out.ProblemLabels, label)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return AdminContestBatchDetail{}, e
		}
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(DISTINCT contestant) FROM judge.contest_batch_entries WHERE batch_id=$1`, batchID).Scan(&out.Total); err != nil {
		return AdminContestBatchDetail{}, err
	}
	out.Page, out.PageSize = page, pageSize
	offset, hasPage := adminBatchPageOffset(page, pageSize, out.Total)
	if !hasPage {
		if err = tx.Commit(); err != nil {
			return AdminContestBatchDetail{}, err
		}
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT contestant FROM (SELECT DISTINCT contestant FROM judge.contest_batch_entries WHERE batch_id=$1) names ORDER BY lower(contestant),contestant LIMIT $2 OFFSET $3`, batchID, pageSize, offset)
	if err != nil {
		return AdminContestBatchDetail{}, err
	}
	nameSet := make(map[string]int)
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return AdminContestBatchDetail{}, err
		}
		nameSet[name] = len(out.Contestants)
		out.Contestants = append(out.Contestants, AdminContestBatchContestant{Name: name, Programs: []AdminContestBatchProgram{}})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return AdminContestBatchDetail{}, err
	}
	if len(nameSet) > 0 {
		rows, err = tx.QueryContext(ctx, `SELECT e.contestant,e.label,e.submission_id,
	 CASE WHEN e.status NOT IN ('done','failed') AND r.data->'revision'->>'status'='running' THEN 'running' ELSE e.status END,
	 CASE WHEN e.status NOT IN ('done','failed') AND r.data->'revision'->>'status' IN ('queued','running') THEN r.data->'revision'->>'status' ELSE e.verdict END,
	 e.score,e.max_score
	 FROM judge.contest_batch_entries e
		LEFT JOIN judge.submissions s ON s.id=e.submission_id::text AND s.deleted_at IS NULL
	 LEFT JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL
	 JOIN (SELECT contestant FROM (SELECT contestant,row_number() OVER(PARTITION BY contestant ORDER BY contestant) AS row_no FROM judge.contest_batch_entries WHERE batch_id=$1) names WHERE row_no=1 ORDER BY lower(contestant),contestant LIMIT $2 OFFSET $3) page ON page.contestant=e.contestant
		 WHERE e.batch_id=$1 ORDER BY lower(e.contestant),e.contestant,e.label`, batchID, pageSize, offset)
		if err != nil {
			return AdminContestBatchDetail{}, err
		}
		for rows.Next() {
			var name string
			var program AdminContestBatchProgram
			if err = rows.Scan(&name, &program.Label, &program.SubmissionID, &program.Status, &program.Verdict, &program.Score, &program.MaxScore); err != nil {
				rows.Close()
				return AdminContestBatchDetail{}, err
			}
			if idx, ok := nameSet[name]; ok {
				out.Contestants[idx].Programs = append(out.Contestants[idx].Programs, program)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return AdminContestBatchDetail{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return AdminContestBatchDetail{}, err
	}
	return out, nil
}

func (s *Service) AdminContestBatchLog(ctx context.Context, actor, batchID uuid.UUID, after int64) (ContestBatchView, error) {
	if s.db == nil || actor == uuid.Nil || batchID == uuid.Nil || after < 0 || s.identities == nil || !s.identities.IsAdmin(actor) {
		return ContestBatchView{}, ErrSubmissionForbidden
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ContestBatchView{}, err
	}
	defer tx.Rollback()
	v, err := loadContestBatchViewAdmin(ctx, tx, batchID, after)
	if err != nil {
		return ContestBatchView{}, err
	}
	if err = tx.Commit(); err != nil {
		return ContestBatchView{}, err
	}
	return v, nil
}
