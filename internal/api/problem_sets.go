package api

import (
	"context"
	"database/sql"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type setMeta struct {
	ID            uuid.UUID  `json:"id"`
	Name          string     `json:"name"`
	Description   string     `json:"description"`
	OwnerID       *uuid.UUID `json:"ownerId,omitempty"`
	TeamID        *uuid.UUID `json:"teamId,omitempty"`
	TeamName      *string    `json:"teamName,omitempty"`
	IsPublic      bool       `json:"isPublic"`
	Version       int        `json:"version"`
	CanEdit       bool       `json:"canEdit"`
	CanViewScores bool       `json:"canViewScores"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}
type setRowQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const problemSetAuthorizedCTE = `WITH authorized_sets AS (
 SELECT x.id,x.owner_id,x.team_id,x.current_version,x.created_at,x.updated_at,
        r.name,r.description,r.is_public,d.data->>'name' AS team_name,
        COALESCE(x.owner_id=v.id,false) AS owned,(m.id IS NOT NULL) AS team_member
 FROM problem.sets x
 JOIN problem.set_revisions r ON r.set_id=x.id AND r.version=x.current_version
 JOIN auth.users v ON v.id=$2 AND v.is_active
 LEFT JOIN domain.domains d ON d.parent_id='' AND d.id=x.team_id
      AND d.deleted_at IS NULL AND d.data->>'kind'='team'
 LEFT JOIN domain.members m ON m.parent_id=x.team_id AND m.id=v.id::text
      AND m.deleted_at IS NULL
      AND NOT EXISTS(SELECT 1 FROM domain.blacklists b
        WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL)
 WHERE x.team_id IS NULL OR d.id IS NOT NULL
), visible_sets AS (
 SELECT * FROM authorized_sets WHERE owned OR team_member OR is_public
) `

func problemSetPageParams(r *http.Request, defaultSize int) (int, int, bool) {
	page, size := 1, defaultSize
	if raw := r.URL.Query().Get("page"); raw != "" {
		v, e := strconv.Atoi(raw)
		if e != nil || v < 1 || v > 10000 {
			return 0, 0, false
		}
		page = v
	}
	if raw := r.URL.Query().Get("pageSize"); raw != "" {
		v, e := strconv.Atoi(raw)
		if e != nil || v < 1 {
			return 0, 0, false
		}
		if v > 100 {
			v = 100
		}
		size = v
	}
	return page, size, true
}

func problemSetMetadata(ctx context.Context, q setRowQuery, id, actor uuid.UUID) (setMeta, error) {
	var m setMeta
	var owner, team, name sql.NullString
	err := q.QueryRowContext(ctx, problemSetAuthorizedCTE+` SELECT id,name,description,owner_id,team_id,team_name,is_public,current_version,owned OR team_member,team_member,created_at,updated_at FROM visible_sets WHERE id=$1`, id, actor).Scan(&m.ID, &m.Name, &m.Description, &owner, &team, &name, &m.IsPublic, &m.Version, &m.CanEdit, &m.CanViewScores, &m.CreatedAt, &m.UpdatedAt)
	if owner.Valid {
		v, _ := uuid.Parse(owner.String)
		m.OwnerID = &v
	}
	if team.Valid {
		v, _ := uuid.Parse(team.String)
		m.TeamID = &v
	}
	if name.Valid {
		m.TeamName = &name.String
	}
	return m, err
}
func (s *Server) problemSetMetadata(ctx context.Context, q setRowQuery, id, actor uuid.UUID) (setMeta, error) {
	return problemSetMetadata(ctx, q, id, actor)
}
func (s *Server) problemSetProblemPage(ctx context.Context, tx *sql.Tx, actor, id uuid.UUID, version, page, pageSize int) ([]problem.ProblemSummary, int, error) {
	return s.problemService.ListProblemSetPage(ctx, tx, actor, id, version, page, pageSize)
}
func (s *Server) problemSets(w http.ResponseWriter, r *http.Request) {
	a, _ := s.auth.ContextUser(r.Context())
	page, size, ok := problemSetPageParams(r, 20)
	if !ok {
		httpx.Fail(w, r, 400, "invalid_input", "invalid pagination", nil)
		return
	}
	var team any
	if raw := strings.TrimSpace(r.URL.Query().Get("teamId")); raw != "" {
		id, e := uuid.Parse(raw)
		if e != nil {
			httpx.Fail(w, r, 400, "invalid_input", "invalid teamId", nil)
			return
		}
		team = id.String()
	}
	scope := r.URL.Query().Get("scope")
	if scope != "" && scope != "public" && scope != "mine" {
		httpx.Fail(w, r, 400, "invalid_input", "invalid problem set scope", nil)
		return
	}
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	if !utf8.ValidString(search) || strings.ContainsRune(search, 0) || utf8.RuneCountInString(search) > 200 {
		httpx.Fail(w, r, 400, "invalid_input", "invalid search query", nil)
		return
	}
	tx, e := s.stateStore.DB.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if e != nil {
		httpx.Fail(w, r, 500, "database_error", "problem sets unavailable", nil)
		return
	}
	defer tx.Rollback()
	const listFilter = ` WHERE ($1::uuid IS NULL OR team_id=$1::text)
   AND ($3='' OR ($3='public' AND is_public) OR ($3='mine' AND owner_id=$2))
   AND ($4='' OR strpos(lower(name),lower($4))>0 OR strpos(lower(description),lower($4))>0)`
	listQuery := problemSetAuthorizedCTE + `
 SELECT id,name,description,owner_id,team_id,team_name,is_public,current_version,
        owned OR team_member,team_member,created_at,updated_at,count(*) OVER()
 FROM visible_sets` + listFilter + ` ORDER BY updated_at DESC,id LIMIT $5 OFFSET $6`
	rows, e := tx.QueryContext(r.Context(), listQuery, team, a.ID, scope, search, size, (page-1)*size)
	if e != nil {
		httpx.Fail(w, r, 500, "database_error", "problem sets unavailable", nil)
		return
	}
	defer rows.Close()
	items := []setMeta{}
	total := 0
	for rows.Next() {
		var m setMeta
		var owner, tid sql.NullString
		var teamName sql.NullString
		if e = rows.Scan(&m.ID, &m.Name, &m.Description, &owner, &tid, &teamName, &m.IsPublic, &m.Version, &m.CanEdit, &m.CanViewScores, &m.CreatedAt, &m.UpdatedAt, &total); e != nil {
			httpx.Fail(w, r, 500, "database_error", "problem sets unavailable", nil)
			return
		}
		if owner.Valid {
			id, _ := uuid.Parse(owner.String)
			m.OwnerID = &id
		}
		if tid.Valid {
			id, _ := uuid.Parse(tid.String)
			m.TeamID = &id
		}
		if teamName.Valid {
			m.TeamName = &teamName.String
		}
		items = append(items, m)
	}
	if err := rows.Err(); err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem sets unavailable", nil)
		return
	}
	if len(items) == 0 {
		countQuery := problemSetAuthorizedCTE + ` SELECT count(*) FROM visible_sets` + listFilter
		if e = tx.QueryRowContext(r.Context(), countQuery, team, a.ID, scope, search).Scan(&total); e != nil {
			httpx.Fail(w, r, 500, "database_error", "problem sets unavailable", nil)
			return
		}
	}
	if e = tx.Commit(); e != nil {
		httpx.Fail(w, r, 500, "database_error", "problem sets unavailable", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
}
func (s *Server) problemSetDetail(w http.ResponseWriter, r *http.Request) {
	a, _ := s.auth.ContextUser(r.Context())
	id, e := uuid.Parse(chi.URLParam(r, "id"))
	m, err := s.problemSetMetadata(r.Context(), s.stateStore.DB, id, a.ID)
	if e != nil || err != nil {
		httpx.Fail(w, r, 404, "not_found", "problem set not found", nil)
		return
	}
	httpx.Write(w, r, 200, m)
}
func (s *Server) problemSetHistory(w http.ResponseWriter, r *http.Request) {
	a, _ := s.auth.ContextUser(r.Context())
	id, e := uuid.Parse(chi.URLParam(r, "id"))
	tx, err := s.stateStore.DB.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "history unavailable", nil)
		return
	}
	defer tx.Rollback()
	m, err := s.problemSetMetadata(r.Context(), tx, id, a.ID)
	if e != nil || err != nil || !m.CanEdit {
		httpx.Fail(w, r, 404, "not_found", "problem set not found", nil)
		return
	}
	page, size, ok := problemSetPageParams(r, 20)
	if !ok {
		httpx.Fail(w, r, 400, "invalid_input", "invalid pagination", nil)
		return
	}
	rows, err := tx.QueryContext(r.Context(), `SELECT version,name,is_public,created_at,count(*) OVER() FROM problem.set_revisions WHERE set_id=$1 ORDER BY version DESC LIMIT $2 OFFSET $3`, id, size, (page-1)*size)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "history unavailable", nil)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	total := 0
	for rows.Next() {
		var v int
		var name string
		var public bool
		var at time.Time
		if err = rows.Scan(&v, &name, &public, &at, &total); err != nil {
			httpx.Fail(w, r, 500, "database_error", "history unavailable", nil)
			return
		}
		items = append(items, map[string]any{"version": v, "name": name, "isPublic": public, "createdAt": at})
	}
	if err = rows.Err(); err != nil {
		httpx.Fail(w, r, 500, "database_error", "history unavailable", nil)
		return
	}
	if len(items) == 0 {
		if err = tx.QueryRowContext(r.Context(), `SELECT count(*) FROM problem.set_revisions WHERE set_id=$1`, id).Scan(&total); err != nil {
			httpx.Fail(w, r, 500, "database_error", "history unavailable", nil)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		httpx.Fail(w, r, 500, "database_error", "history unavailable", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
}
func (s *Server) problemSetProblems(w http.ResponseWriter, r *http.Request) {
	a, _ := s.auth.ContextUser(r.Context())
	id, e := uuid.Parse(chi.URLParam(r, "id"))
	if e != nil {
		httpx.Fail(w, r, 404, "not_found", "problem set not found", nil)
		return
	}
	page, size, ok := problemSetPageParams(r, 20)
	if !ok {
		httpx.Fail(w, r, 400, "invalid_input", "invalid pagination", nil)
		return
	}
	tx, err := s.stateStore.DB.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem list unavailable", nil)
		return
	}
	defer tx.Rollback()
	m, err := s.problemSetMetadata(r.Context(), tx, id, a.ID)
	if err != nil {
		httpx.Fail(w, r, 404, "not_found", "problem set not found", nil)
		return
	}
	items, total, err := s.problemSetProblemPage(r.Context(), tx, a.ID, id, m.Version, page, size)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem list unavailable", nil)
		return
	}
	if err = tx.Commit(); err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem list unavailable", nil)
		return
	}
	ids := make([]uuid.UUID, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	statuses, err := s.judgeService.ProblemActorStatuses(a.ID, ids)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem status unavailable", nil)
		return
	}
	for i := range items {
		items[i].MyStatus = statuses[items[i].ID]
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
}
