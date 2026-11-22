package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
)

type problemSetQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type problemSetPatchInput struct {
	ExpectedVersion int        `json:"expectedVersion"`
	Name            *string    `json:"name"`
	Description     *string    `json:"description"`
	IsPublic        *bool      `json:"isPublic"`
	AddProblemID    *uuid.UUID `json:"addProblemId"`
	RemoveProblemID *uuid.UUID `json:"removeProblemId"`
}

func validateSetText(name, description string) bool {
	name = strings.TrimSpace(name)
	return name != "" && utf8.RuneCountInString(name) <= 160 && utf8.RuneCountInString(description) <= 10000
}

func activeSetTeamMember(ctx context.Context, q problemSetQueryer, teamID, actor uuid.UUID) (bool, error) {
	var active bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM team.members m
		JOIN team.teams d ON d.parent_id='' AND d.id=m.parent_id AND d.deleted_at IS NULL
		JOIN auth.users u ON u.id=$2 AND u.is_active
		WHERE m.parent_id=$1 AND m.id=$2::text AND m.deleted_at IS NULL
		AND NOT EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL)
	)`, teamID.String(), actor).Scan(&active)
	return active, err
}

func (s *Server) problemSetCreate(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	var in struct {
		Name        string     `json:"name"`
		Description string     `json:"description"`
		IsPublic    bool       `json:"isPublic"`
		TeamID      *uuid.UUID `json:"teamId"`
	}
	if decode(r, &in) != nil || !validateSetText(in.Name, in.Description) {
		httpx.Fail(w, r, 400, "invalid_input", "invalid problem set", nil)
		return
	}
	tx, err := s.stateStore.DB.BeginTx(r.Context(), nil)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	defer tx.Rollback()
	var owner any = actor.ID
	var team any
	if in.TeamID != nil {
		if *in.TeamID == uuid.Nil {
			httpx.Fail(w, r, 400, "invalid_input", "invalid teamId", nil)
			return
		}
		ok, e := activeSetTeamMember(r.Context(), tx, *in.TeamID, actor.ID)
		if e != nil {
			httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
			return
		}
		if !ok {
			httpx.Fail(w, r, 403, "forbidden", "active team membership required", nil)
			return
		}
		owner, team = nil, in.TeamID.String()
	}
	id, now := uuid.New(), time.Now().UTC()
	if _, err = tx.ExecContext(r.Context(), `INSERT INTO problem.sets(id,owner_id,team_id,current_version,created_at,updated_at) VALUES($1,$2,$3,1,$4,$4)`, id, owner, team, now); err == nil {
		_, err = tx.ExecContext(r.Context(), `INSERT INTO problem.set_revisions(set_id,version,name,description,is_public,created_by,created_at) VALUES($1,1,$2,$3,$4,$5,$6)`, id, strings.TrimSpace(in.Name), in.Description, in.IsPublic, actor.ID, now)
	}
	var m setMeta
	if err == nil {
		m, err = s.problemSetMetadata(r.Context(), tx, id, actor.ID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	httpx.Write(w, r, 201, m)
}

func (s *Server) problemSetPatch(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var in problemSetPatchInput
	if err != nil || decode(r, &in) != nil || in.ExpectedVersion < 1 ||
		(in.AddProblemID != nil && in.RemoveProblemID != nil) ||
		(in.Name == nil && in.Description == nil && in.IsPublic == nil && in.AddProblemID == nil && in.RemoveProblemID == nil) {
		httpx.Fail(w, r, 400, "invalid_input", "invalid problem set update", nil)
		return
	}
	if in.Name != nil && (strings.TrimSpace(*in.Name) == "" || utf8.RuneCountInString(strings.TrimSpace(*in.Name)) > 160) || in.Description != nil && utf8.RuneCountInString(*in.Description) > 10000 {
		httpx.Fail(w, r, 400, "invalid_input", "invalid problem set update", nil)
		return
	}
	tx, err := s.stateStore.DB.BeginTx(r.Context(), nil)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	defer tx.Rollback()
	var version int
	var owner, team sql.NullString
	err = tx.QueryRowContext(r.Context(), `SELECT current_version,owner_id,team_id FROM problem.sets WHERE id=$1 FOR UPDATE`, id).Scan(&version, &owner, &team)
	if errors.Is(err, sql.ErrNoRows) {
		httpx.Fail(w, r, 404, "not_found", "problem set not found", nil)
		return
	}
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	m, err := problemSetMetadata(r.Context(), tx, id, actor.ID)
	if err != nil {
		httpx.Fail(w, r, 404, "not_found", "problem set not found", nil)
		return
	}
	if !m.CanEdit {
		httpx.Fail(w, r, 403, "forbidden", "problem set edit permission required", nil)
		return
	}
	if version != in.ExpectedVersion {
		httpx.Fail(w, r, 409, "version_conflict", "problem set changed; reload and retry", nil)
		return
	}
	name, description, public := m.Name, m.Description, m.IsPublic
	if in.Name != nil {
		name = strings.TrimSpace(*in.Name)
	}
	if in.Description != nil {
		description = *in.Description
	}
	if in.IsPublic != nil {
		public = *in.IsPublic
	}
	if !validateSetText(name, description) {
		httpx.Fail(w, r, 400, "invalid_input", "invalid problem set update", nil)
		return
	}
	var entries []uuid.UUID
	rows, err := tx.QueryContext(r.Context(), `SELECT problem_id FROM problem.set_revision_entries WHERE set_id=$1 AND version=$2 ORDER BY ordinal`, id, version)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	for rows.Next() {
		var p uuid.UUID
		if err = rows.Scan(&p); err != nil {
			break
		}
		entries = append(entries, p)
	}
	if e := rows.Err(); err == nil {
		err = e
	}
	rows.Close()
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	changed := name != m.Name || description != m.Description || public != m.IsPublic
	var operationProblemID *uuid.UUID
	if in.AddProblemID != nil {
		operationProblemID = in.AddProblemID
	}
	if in.RemoveProblemID != nil {
		operationProblemID = in.RemoveProblemID
	}
	var operationSlug string
	if operationProblemID != nil {
		var currentRevision, publishedRevision sql.NullString
		err = tx.QueryRowContext(r.Context(), `SELECT slug,current_revision_id,published_revision_id FROM problem.problems WHERE id=$1 AND deleted_at IS NULL`, *operationProblemID).Scan(&operationSlug, &currentRevision, &publishedRevision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
			return
		}
		if err != nil {
			httpx.Fail(w, r, 404, "not_found", "problem not found", nil)
			return
		}
		canView := s.problemService.CanInTransaction(tx, actor.ID, operationSlug, problem.PermissionView)
		canEdit := s.problemService.CanInTransaction(tx, actor.ID, operationSlug, problem.PermissionEdit)
		if !canView || (publishedRevision.Valid == false && (!canEdit || !currentRevision.Valid)) {
			httpx.Fail(w, r, 404, "not_found", "problem not found", nil)
			return
		}
	}
	if in.AddProblemID != nil {
		found := false
		for _, p := range entries {
			if p == *in.AddProblemID {
				found = true
				break
			}
		}
		if !found {
			if len(entries) >= 500 {
				httpx.Fail(w, r, 400, "entry_limit", "problem set has reached its entry limit", nil)
				return
			}
			entries = append(entries, *in.AddProblemID)
			changed = true
		}
	}
	if in.RemoveProblemID != nil {
		idx := -1
		for i, p := range entries {
			if p == *in.RemoveProblemID {
				idx = i
				break
			}
		}
		if idx >= 0 {
			entries = append(entries[:idx], entries[idx+1:]...)
			changed = true
		}
	}
	if !changed {
		httpx.Write(w, r, 200, m)
		return
	}
	newVersion, now := version+1, time.Now().UTC()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO problem.set_revisions(set_id,version,name,description,is_public,created_by,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, id, newVersion, name, description, public, actor.ID, now)
	for i, p := range entries {
		if err == nil {
			_, err = tx.ExecContext(r.Context(), `INSERT INTO problem.set_revision_entries(set_id,version,ordinal,problem_id) VALUES($1,$2,$3,$4)`, id, newVersion, i, p)
		}
	}
	if err == nil {
		_, err = tx.ExecContext(r.Context(), `UPDATE problem.sets SET current_version=$2,updated_at=$3 WHERE id=$1`, id, newVersion, now)
	}
	if err == nil {
		m, err = s.problemSetMetadata(r.Context(), tx, id, actor.ID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	httpx.Write(w, r, 200, m)
}

func (s *Server) problemSetRestore(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, e1 := uuid.Parse(chi.URLParam(r, "id"))
	version, e2 := 0, error(nil)
	version, e2 = strconv.Atoi(chi.URLParam(r, "version"))
	var in struct {
		ExpectedVersion int `json:"expectedVersion"`
	}
	if e1 != nil || e2 != nil || version < 1 || decode(r, &in) != nil || in.ExpectedVersion < 1 {
		httpx.Fail(w, r, 400, "invalid_input", "invalid problem set restore", nil)
		return
	}
	tx, err := s.stateStore.DB.BeginTx(r.Context(), nil)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	defer tx.Rollback()
	var current int
	err = tx.QueryRowContext(r.Context(), `SELECT current_version FROM problem.sets WHERE id=$1 FOR UPDATE`, id).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		httpx.Fail(w, r, 404, "not_found", "problem set not found", nil)
		return
	}
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	m, err := problemSetMetadata(r.Context(), tx, id, actor.ID)
	if err != nil {
		httpx.Fail(w, r, 404, "not_found", "problem set not found", nil)
		return
	}
	if !m.CanEdit {
		httpx.Fail(w, r, 403, "forbidden", "problem set edit permission required", nil)
		return
	}
	if current != in.ExpectedVersion {
		httpx.Fail(w, r, 409, "version_conflict", "problem set changed; reload and retry", nil)
		return
	}
	var name, description string
	var public bool
	err = tx.QueryRowContext(r.Context(), `SELECT name,description,is_public FROM problem.set_revisions WHERE set_id=$1 AND version=$2`, id, version).Scan(&name, &description, &public)
	if errors.Is(err, sql.ErrNoRows) {
		httpx.Fail(w, r, 404, "not_found", "problem set history not found", nil)
		return
	}
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	newVersion, now := current+1, time.Now().UTC()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO problem.set_revisions(set_id,version,name,description,is_public,created_by,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, id, newVersion, name, description, public, actor.ID, now)
	if err == nil {
		_, err = tx.ExecContext(r.Context(), `INSERT INTO problem.set_revision_entries(set_id,version,ordinal,problem_id) SELECT set_id,$3,ordinal,problem_id FROM problem.set_revision_entries WHERE set_id=$1 AND version=$2 ORDER BY ordinal`, id, version, newVersion)
	}
	if err == nil {
		_, err = tx.ExecContext(r.Context(), `UPDATE problem.sets SET current_version=$2,updated_at=$3 WHERE id=$1`, id, newVersion, now)
	}
	if err == nil {
		m, err = problemSetMetadata(r.Context(), tx, id, actor.ID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "problem set unavailable", nil)
		return
	}
	httpx.Write(w, r, 200, m)
}
