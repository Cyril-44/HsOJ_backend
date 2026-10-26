package problem

import (
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
)

// EditorSnapshot contains editable current state, without histories or statistics.
type EditorSnapshot struct {
	ProblemSummary
	Permissions *ProblemPermissions `json:"permissions"`
}

func (s *Service) Editor(actor uuid.UUID, slug string) (EditorSnapshot, error) {
	if s.db == nil {
		if !s.Can(actor, slug, PermissionEdit) {
			return EditorSnapshot{}, ErrNotFound
		}
		detail, err := s.SystemProblem(slug)
		if err != nil {
			return EditorSnapshot{}, err
		}
		if detail.DeletedAt != nil {
			return EditorSnapshot{}, ErrNotFound
		}
		permissions := &ProblemPermissions{Edit: true, AssignPermissions: s.Can(actor, slug, PermissionManage)}
		return EditorSnapshot{detail.ProblemSummary, permissions}, nil
	}
	prefix, args := s.directoryRights(actor, directoryCandidates(ListFilter{}, slug))
	var p, r, b, m []byte
	var owner bool
	err := s.db.QueryRow(prefix+` SELECT p.data-'publishedBaseline',r.data,COALESCE(b.data,'{}'),
 jsonb_build_object('meta',p.data->'meta','languages',p.data->'problem'->'languages'),p.owner
 FROM rights p JOIN problem.revisions r ON r.parent_id=p.id AND r.id=p.data->'problem'->>'currentRevisionId' AND r.deleted_at IS NULL
 LEFT JOIN problem.banks b ON b.id=p.data->'problem'->>'bankId' AND b.deleted_at IS NULL WHERE p.can_edit`, args...).Scan(&p, &r, &b, &m, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return EditorSnapshot{}, ErrNotFound
	}
	if err != nil {
		return EditorSnapshot{}, err
	}
	summary, err := decodeDirectorySummary(p, r, b, m)
	if err != nil {
		return EditorSnapshot{}, err
	}
	return EditorSnapshot{summary, &ProblemPermissions{Edit: true, AssignPermissions: owner}}, nil
}

func (s *Service) databaseRevisionHistory(actor uuid.UUID, slug string) ([]Revision, error) {
	prefix, args, err := s.directoryVisible(actor, ListFilter{}, slug)
	if err != nil {
		return nil, err
	}
	// Only the requested problem's revision rows participate in history reads.
	rows, err := s.db.Query(prefix+` SELECT v.can_edit,r.data FROM visible v JOIN problem.revisions r ON r.parent_id=v.id AND r.deleted_at IS NULL
 WHERE v.can_edit OR (r.data->>'state'='active' AND r.data->>'publishedAt' IS NOT NULL)
 ORDER BY (r.data->>'revisionNo')::int DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Revision{}
	for rows.Next() {
		var edit bool
		var raw []byte
		var value revisionRow
		if err := rows.Scan(&edit, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		if !edit {
			value.TypeConfig = projectedTypeConfig(value.TypeConfig)
		}
		out = append(out, value.Revision)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}
