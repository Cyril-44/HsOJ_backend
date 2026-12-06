package api

import (
	"database/sql"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
)

type problemSetScoreCell struct {
	ProblemID uuid.UUID `json:"problemId"`
	Score     float64   `json:"score"`
}

type problemSetScoreUser struct {
	UserID      uuid.UUID             `json:"userId"`
	DisplayName string                `json:"displayName"`
	Scores      []problemSetScoreCell `json:"scores"`
}

func (s *Server) problemSetScores(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.auth.ContextUser(r.Context())
	if !ok || s.stateStore == nil {
		httpx.Fail(w, r, http.StatusUnauthorized, "unauthorized", "authentication required", nil)
		return
	}
	id, err := pathUUID(r, "id")
	if err != nil || id == uuid.Nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid problem set id", nil)
		return
	}
	page, err1 := scorePageParam(r, "page", 1, 1_000_000)
	pageSize, err2 := scorePageParam(r, "pageSize", 50, 200)
	problemPage, err3 := scorePageParam(r, "problemPage", 1, 1_000_000)
	problemPageSize, err4 := scorePageParam(r, "problemPageSize", 50, 200)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || int64(page-1)*int64(pageSize) > math.MaxInt32 || int64(problemPage-1)*int64(problemPageSize) > math.MaxInt32 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid page parameters", nil)
		return
	}
	ctx := r.Context()
	tx, err := s.stateStore.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set scores unavailable", nil)
		return
	}
	defer tx.Rollback()
	meta, err := s.problemSetMetadata(ctx, tx, id, actor.ID)
	if err != nil {
		if err == sql.ErrNoRows {
			httpx.Fail(w, r, 404, "not_found", "problem set unavailable", nil)
		} else {
			httpx.Fail(w, r, 500, "database_error", "problem set scores unavailable", nil)
		}
		return
	}
	if !meta.CanViewScores || meta.TeamID == nil {
		httpx.Fail(w, r, 403, "forbidden", "problem set scores unavailable", nil)
		return
	}
	problems, problemTotal, err := s.problemSetProblemPage(ctx, tx, actor.ID, id, meta.Version, problemPage, problemPageSize)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set scores unavailable", nil)
		return
	}
	problemIDs := make([]string, len(problems))
	for i, p := range problems {
		problemIDs[i] = p.ID.String()
	}
	var total int
	rosterWhere := `m.parent_id=$1 AND m.deleted_at IS NULL AND u.is_active AND NOT EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL)`
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM team.members m JOIN auth.users u ON u.id=m.id::uuid JOIN team.teams d ON d.parent_id='' AND d.id=m.parent_id AND d.deleted_at IS NULL WHERE `+rosterWhere, meta.TeamID.String()).Scan(&total); err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set scores unavailable", nil)
		return
	}
	offset := (page - 1) * pageSize
	users, err := tx.QueryContext(ctx, `SELECT u.id,u.display_name FROM team.members m JOIN auth.users u ON u.id=m.id::uuid JOIN team.teams d ON d.parent_id='' AND d.id=m.parent_id AND d.deleted_at IS NULL WHERE `+rosterWhere+` ORDER BY lower(u.display_name),u.id LIMIT $2 OFFSET $3`, meta.TeamID.String(), pageSize, offset)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set scores unavailable", nil)
		return
	}
	items := make([]problemSetScoreUser, 0, pageSize)
	memberIDs := make([]string, 0, pageSize)
	for users.Next() {
		var it problemSetScoreUser
		if err = users.Scan(&it.UserID, &it.DisplayName); err != nil {
			break
		}
		it.Scores = make([]problemSetScoreCell, 0)
		items = append(items, it)
		memberIDs = append(memberIDs, it.UserID.String())
	}
	if err == nil {
		err = users.Err()
	}
	users.Close()
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set scores unavailable", nil)
		return
	}
	if len(memberIDs) > 0 && len(problemIDs) > 0 {
		scores, e := tx.QueryContext(ctx, `SELECT s.data->'submission'->>'userId',s.data->'submission'->>'problemId',MAX((r.data->'revision'->>'score')::double precision) FROM judge.submissions s JOIN judge.revisions r ON r.parent_id=s.id AND r.deleted_at IS NULL WHERE s.deleted_at IS NULL AND s.data->'submission'->>'userId'=ANY($1::text[]) AND s.data->'submission'->>'problemId'=ANY($2::text[]) AND COALESCE(s.data->'submission'->>'contestId','00000000-0000-0000-0000-000000000000')='00000000-0000-0000-0000-000000000000' AND COALESCE((s.data->'submission'->>'temporary')::boolean,false)=false AND s.data->'submission'->>'batchId' IS NULL AND r.data->'revision'->>'status'='done' AND COALESCE(r.data->'revision'->>'verdictCode','') NOT IN ('compile_error','system_error','judge_error','uke') GROUP BY 1,2 ORDER BY 2`, memberIDs, problemIDs)
		if e != nil {
			httpx.Fail(w, r, 500, "database_error", "problem set scores unavailable", nil)
			return
		}
		byUser := make(map[uuid.UUID]int, len(items))
		for i := range items {
			byUser[items[i].UserID] = i
		}
		for scores.Next() {
			var userID, problemID uuid.UUID
			var score float64
			if e = scores.Scan(&userID, &problemID, &score); e != nil {
				break
			}
			if ix, ok := byUser[userID]; ok {
				items[ix].Scores = append(items[ix].Scores, problemSetScoreCell{ProblemID: problemID, Score: score})
			}
		}
		if e == nil {
			e = scores.Err()
		}
		scores.Close()
		if e != nil {
			httpx.Fail(w, r, 500, "database_error", "problem set scores unavailable", nil)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set scores unavailable", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": pageSize, "problems": problems, "problemTotal": problemTotal, "problemPage": problemPage, "problemPageSize": problemPageSize})
}

func scorePageParam(r *http.Request, key string, fallback, max int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		return 0, strconv.ErrSyntax
	}
	return n, nil
}
