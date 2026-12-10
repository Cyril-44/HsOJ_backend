package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	adminBatchDefaultPageSize = 50
	adminBatchMaxPageSize     = 100
)

type AdminContestBatchSummary struct {
	ID               uuid.UUID                `json:"id"`
	ContestID        uuid.UUID                `json:"contestId"`
	Name             string                   `json:"name"`
	ContestTitle     string                   `json:"contestTitle"`
	OwnerID          uuid.UUID                `json:"ownerId"`
	OwnerName        string                   `json:"ownerName"`
	CreatedAt        time.Time                `json:"createdAt"`
	TerminatedAt     *time.Time               `json:"terminatedAt,omitempty"`
	Status           string                   `json:"status"`
	TotalContestants int                      `json:"totalContestants"`
	TotalSolutions   int                      `json:"totalSolutions"`
	TotalProblems    int                      `json:"totalProblems"`
	SkippedCount     int                      `json:"skippedCount"`
	Preparation      *ContestBatchPreparation `json:"preparation,omitempty"`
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
	Rank     int                        `json:"rank"`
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

// AdminContestBatches returns metadata for the admin.submissions.view HTTP
// surface. Callers must authorize the capability before calling this method.
func (s *Service) AdminContestBatches(ctx context.Context, actor uuid.UUID, q, status, user string, createdFrom, createdBefore *time.Time, page, pageSize int) ([]AdminContestBatchSummary, int, error) {
	if s.db == nil || actor == uuid.Nil {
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
	const filters = `WHERE ($1='' OR b.id::text ILIKE '%'||$1||'%' OR COALESCE(c.data->>'name','') ILIKE '%'||$1||'%' OR b.name ILIKE '%'||$1||'%')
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
	rows, err := tx.QueryContext(ctx, `SELECT b.id,b.contest_id::uuid,COALESCE(NULLIF(btrim(b.name),''),COALESCE(c.data->>'name','')),COALESCE(c.data->>'name',''),b.owner_id,u.display_name,b.created_at,b.status,b.total_contestants,b.total_solutions,b.total_problems,b.skipped_count,b.preparation,b.terminated_at
 FROM judge.contest_batches b JOIN contest.contests c ON c.id=b.contest_id JOIN auth.users u ON u.id=b.owner_id `+filters+`
	ORDER BY b.created_at DESC,b.id DESC LIMIT $7 OFFSET $8`, q, status, userID, user, createdFrom, createdBefore, pageSize, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := make([]AdminContestBatchSummary, 0, pageSize)
	for rows.Next() {
		var item AdminContestBatchSummary
		var prepRaw []byte
		if err := rows.Scan(&item.ID, &item.ContestID, &item.Name, &item.ContestTitle, &item.OwnerID, &item.OwnerName, &item.CreatedAt, &item.Status, &item.TotalContestants, &item.TotalSolutions, &item.TotalProblems, &item.SkippedCount, &prepRaw, &item.TerminatedAt); err != nil {
			return nil, 0, err
		}
		if item.Status == "preparing" || item.Status == "failed" {
			item.Preparation = &ContestBatchPreparation{}
			if err := json.Unmarshal(prepRaw, item.Preparation); err != nil {
				return nil, 0, err
			}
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

// AdminContestBatch returns grouped metadata. The HTTP capability guard
// authorizes access; includeSubmissionIDs is true only for full administrators.
func (s *Service) AdminContestBatch(ctx context.Context, actor, batchID uuid.UUID, includeSubmissionIDs bool, opts BatchReadOptions) (AdminContestBatchDetail, error) {
	if s.db == nil || actor == uuid.Nil || batchID == uuid.Nil {
		return AdminContestBatchDetail{}, ErrSubmissionForbidden
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return AdminContestBatchDetail{}, err
	}
	defer tx.Rollback()
	out := AdminContestBatchDetail{ProblemLabels: []string{}, Contestants: []AdminContestBatchContestant{}}
	var labelsRaw, contestProblemsRaw, preparationRaw []byte
	err = tx.QueryRowContext(ctx, `SELECT b.id,b.contest_id::uuid,COALESCE(NULLIF(btrim(b.name),''),COALESCE(c.data->>'name','')),COALESCE(c.data->>'name',''),b.owner_id,u.display_name,b.created_at,b.status,b.total_contestants,b.total_solutions,b.total_problems,b.skipped_count,b.problem_labels,COALESCE(c.data->'problems','[]'::jsonb),b.preparation,b.terminated_at
	FROM judge.contest_batches b JOIN contest.contests c ON c.id=b.contest_id JOIN auth.users u ON u.id=b.owner_id WHERE b.id=$1`, batchID).Scan(&out.Batch.ID, &out.Batch.ContestID, &out.Batch.Name, &out.Batch.ContestTitle, &out.Batch.OwnerID, &out.Batch.OwnerName, &out.Batch.CreatedAt, &out.Batch.Status, &out.Batch.TotalContestants, &out.Batch.TotalSolutions, &out.Batch.TotalProblems, &out.Batch.SkippedCount, &labelsRaw, &contestProblemsRaw, &preparationRaw, &out.Batch.TerminatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AdminContestBatchDetail{}, ErrSubmissionNotFound
	}
	if err != nil {
		return AdminContestBatchDetail{}, err
	}
	if out.Batch.Status == "preparing" || out.Batch.Status == "failed" {
		out.Batch.Preparation = &ContestBatchPreparation{}
		if err = json.Unmarshal(preparationRaw, out.Batch.Preparation); err != nil {
			return AdminContestBatchDetail{}, err
		}
	}
	if len(labelsRaw) > 0 {
		if err = json.Unmarshal(labelsRaw, &out.ProblemLabels); err != nil {
			return AdminContestBatchDetail{}, err
		}
	}
	if out.ProblemLabels == nil {
		out.ProblemLabels = []string{}
	}
	if len(out.ProblemLabels) == 0 && len(contestProblemsRaw) > 0 {
		var cp []struct {
			Label string `json:"label"`
		}
		if json.Unmarshal(contestProblemsRaw, &cp) == nil {
			for _, item := range cp {
				if trimmed := strings.TrimSpace(item.Label); trimmed != "" {
					out.ProblemLabels = append(out.ProblemLabels, trimmed)
				}
			}
		}
	}
	labelOrder := buildLabelOrder(out.ProblemLabels)
	canonicalByFold := make(map[string]string, len(out.ProblemLabels))
	for _, l := range out.ProblemLabels {
		canonicalByFold[strings.ToLower(l)] = l
	}
	entries, err := batchStandings(ctx, tx, batchID, includeSubmissionIDs, opts, out.Batch.TotalContestants)
	if err != nil {
		return AdminContestBatchDetail{}, err
	}
	nameSet := make(map[string]int)
	var extraLabels []string
	extraSeen := make(map[string]bool)
	for _, entry := range entries {
		name := entry.Contestant
		program := AdminContestBatchProgram{Label: entry.Label, SubmissionID: entry.SubmissionID, Status: entry.Status, Verdict: entry.Verdict, Score: entry.Score, MaxScore: entry.MaxScore}
		fold := strings.ToLower(program.Label)
		if canonical, ok := canonicalByFold[fold]; ok {
			program.Label = canonical
		} else if !extraSeen[fold] {
			extraSeen[fold] = true
			canonicalByFold[fold] = program.Label
			extraLabels = append(extraLabels, program.Label)
		}
		idx, ok := nameSet[name]
		if !ok {
			idx = len(out.Contestants)
			nameSet[name] = idx
			out.Contestants = append(out.Contestants, AdminContestBatchContestant{Rank: entry.Rank, Name: name, Programs: []AdminContestBatchProgram{}})
		}
		out.Contestants[idx].Programs = append(out.Contestants[idx].Programs, program)
	}
	if len(extraLabels) > 0 {
		sort.Strings(extraLabels)
		out.ProblemLabels = append(out.ProblemLabels, extraLabels...)
		labelOrder = buildLabelOrder(out.ProblemLabels)
	}
	for i := range out.Contestants {
		progs := out.Contestants[i].Programs
		sort.SliceStable(progs, func(a, b int) bool {
			ra, okA := labelRank(labelOrder, progs[a].Label)
			rb, okB := labelRank(labelOrder, progs[b].Label)
			if okA && okB && ra != rb {
				return ra < rb
			}
			return progs[a].Label < progs[b].Label
		})
	}
	out.Total = out.Batch.TotalContestants
	out.Page = max(1, opts.Page)
	out.PageSize = ContestBatchPageSize
	if err = tx.Commit(); err != nil {
		return AdminContestBatchDetail{}, err
	}
	return out, nil
}

// AdminContestBatchLog returns the global metadata-only audit projection.
// Callers must authorize admin.submissions.view before calling this method.
func (s *Service) AdminContestBatchLog(ctx context.Context, actor, batchID uuid.UUID, after int64, includeSubmissionIDs bool, opts BatchReadOptions) (ContestBatchView, error) {
	if s.db == nil || actor == uuid.Nil || batchID == uuid.Nil || after < 0 {
		return ContestBatchView{}, ErrSubmissionForbidden
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ContestBatchView{}, err
	}
	defer tx.Rollback()
	v, err := loadContestBatchViewScoped(ctx, tx, uuid.Nil, uuid.Nil, batchID, after, false, true, includeSubmissionIDs, opts)
	if err != nil {
		return ContestBatchView{}, err
	}
	if err = tx.Commit(); err != nil {
		return ContestBatchView{}, err
	}
	return v, nil
}
