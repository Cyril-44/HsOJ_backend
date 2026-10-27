package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"hsoj/internal/problem"
)

type legacyProblem struct {
	Problem struct {
		problem.Problem
		DomainID uuid.UUID `json:"domainId"`
		Exposed  bool      `json:"isGloballyExposed"`
	} `json:"problem"`
	Meta              map[string]any `json:"meta"`
	PublishedBaseline struct {
		RevisionID uuid.UUID      `json:"revisionId"`
		Metadata   map[string]any `json:"metadata"`
	} `json:"publishedBaseline"`
}
type legacyRevision struct {
	problem.Revision
	Visibility string         `json:"visibility"`
	Metadata   map[string]any `json:"metadata"`
}
type legacyDraft struct {
	TypeCode    string               `json:"typeCode"`
	SubtaskMode bool                 `json:"subtaskMode"`
	Groups      []problem.DraftGroup `json:"groups"`
	Reason      string               `json:"reason"`
	UpdatedAt   time.Time            `json:"updatedAt"`
	UpdatedBy   uuid.UUID            `json:"updatedBy"`
}
type legacyFileManifest struct {
	ID        uuid.UUID
	Revision  int
	Operation uuid.UUID
	Action    string
	Actor     uuid.UUID
	Reason    string
	CreatedAt time.Time
}
type legacyAccount struct {
	ID      uuid.UUID
	Email   string
	Profile map[string]any
}
type legacyModel struct {
	Aliases          map[uuid.UUID]uuid.UUID
	Problems         []legacyProblem
	Users            map[uuid.UUID]legacyAccount
	Domains          map[uuid.UUID]bool
	Files            map[uuid.UUID]bool
	PersonalProfiles map[uuid.UUID]map[string]any
	Tables           []string
}
type legacyACLChange struct {
	ID     uuid.UUID
	Actor  uuid.UUID
	Reason string
	At     time.Time
	Rows   []legacyACLRow
}
type legacyACLRow struct {
	ID     uuid.UUID
	Before *problem.Grant
	After  *problem.Grant
}
type problemSource struct {
	ACLChanges []legacyACLChange
	Revisions  []legacyRevision
	Drafts     []legacyDraft
	Testdata   []problem.TestDataRevision
	Grants     []problem.Grant
	Files      []legacyFileManifest
}

func readLegacy(ctx context.Context, src pgx.Tx, result *report, identityArchive, bank string) (*legacyModel, error) {
	model := &legacyModel{Aliases: map[uuid.UUID]uuid.UUID{}, Users: map[uuid.UUID]legacyAccount{}, Domains: map[uuid.UUID]bool{}, Files: map[uuid.UUID]bool{}, PersonalProfiles: map[uuid.UUID]map[string]any{}}
	rows, err := src.Query(ctx, `SELECT table_schema||'.'||table_name FROM information_schema.tables WHERE table_schema=ANY($1::text[]) AND table_type='BASE TABLE' ORDER BY table_schema,table_name`, []string{"auth", "domain", "problem", "content", "judge", "translate", "storage", "audit"})
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		model.Tables = append(model.Tables, name)
	}
	rows.Close()
	for _, table := range model.Tables {
		var n int64
		if err := src.QueryRow(ctx, `SELECT count(*) FROM `+qualified(table).Sanitize()).Scan(&n); err != nil {
			return nil, err
		}
		result.SourceTables[table] = n
	}
	rows, err = src.Query(ctx, `SELECT id,email,profile FROM auth.users`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		var profile map[string]any
		var email string
		if err := rows.Scan(&id, &email, &profile); err != nil {
			return nil, err
		}
		model.Users[id] = legacyAccount{ID: id, Email: email, Profile: profile}
	}
	rows.Close()
	if err := readIdentityAliases(identityArchive, model, result); err != nil {
		return nil, err
	}
	rows, err = src.Query(ctx, `SELECT id FROM domain.domains`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		model.Domains[id] = true
	}
	rows.Close()
	if !model.Domains[uuid.Nil] {
		return nil, fmt.Errorf("source root domain is missing")
	}
	rows, err = src.Query(ctx, `SELECT id FROM storage.files`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		model.Files[id] = true
	}
	rows.Close()
	if _, ok := result.SourceTables["domain.personal_profiles"]; ok {
		rows, err = src.Query(ctx, `SELECT id,data FROM domain.personal_profiles WHERE deleted_at IS NULL`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id uuid.UUID
			var value map[string]any
			if err := rows.Scan(&id, &value); err != nil {
				return nil, err
			}
			if _, ok := model.Users[id]; !ok {
				return nil, fmt.Errorf("personal profile references an unknown account %s", id)
			}
			model.PersonalProfiles[id] = value
		}
		rows.Close()
	}
	for id, personal := range model.PersonalProfiles {
		profile := sourceJSON(jsonBytes(model.Users[id].Profile))
		if err := mergePersonalProfile(id, profile, personal); err != nil {
			return nil, err
		}
	}
	var bankID string
	if bank != "" {
		if err := src.QueryRow(ctx, `SELECT id FROM problem.banks WHERE lower(data->>'slug')=$1 AND deleted_at IS NULL`, strings.ToLower(strings.TrimSpace(bank))).Scan(&bankID); err != nil {
			return nil, fmt.Errorf("selected problem bank does not exist")
		}
		result.Bank = strings.ToLower(strings.TrimSpace(bank))
	}
	rows, err = src.Query(ctx, `SELECT id,data FROM problem.problems WHERE $1='' OR data->'problem'->>'bankId'=$1 ORDER BY id`, bankID)
	if err != nil {
		return nil, fmt.Errorf("source must use the previous entity-table schema")
	}
	for rows.Next() {
		var id uuid.UUID
		var raw []byte
		var p legacyProblem
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("problem %s: malformed source", id)
		}
		if p.Problem.ID != id {
			return nil, fmt.Errorf("problem %s: identity mismatch", id)
		}
		if _, ok := model.Users[p.Problem.OwnerID]; !ok {
			return nil, fmt.Errorf("problem %s: owner is unknown", id)
		}
		if !model.Domains[p.Problem.DomainID] {
			if _, ok := model.Users[p.Problem.DomainID]; !ok {
				return nil, fmt.Errorf("problem %s: unrecognized domain", id)
			}
		}
		model.Problems = append(model.Problems, p)
	}
	rows.Close()
	result.Problems = len(model.Problems)
	result.SkippedProblems = int(result.SourceTables["problem.problems"]) - result.Problems
	if bank != "" {
		if err := validateSelectedDependencies(ctx, src, model); err != nil {
			return nil, err
		}
	}
	if err := inventoryObjectReferences(ctx, src, model, result); err != nil {
		return nil, err
	}
	for _, p := range model.Problems {
		source, err := readProblemSource(ctx, src, p, model)
		if err != nil {
			return nil, err
		}
		if _, err := buildProblem(p, source, model, time.Now().UTC()); err != nil {
			return nil, fmt.Errorf("problem %s: %w", p.Problem.ID, err)
		}
	}
	result.Problems = len(model.Problems)
	return model, nil
}

func readProblemSource(ctx context.Context, src pgx.Tx, p legacyProblem, model *legacyModel) (problemSource, error) {
	var out problemSource
	for _, table := range []string{"problem.revisions", "problem.drafts", "problem.testdata", "problem.grants"} {
		condition := ""
		if table == "problem.grants" {
			condition = " AND deleted_at IS NULL"
		}
		rows, err := src.Query(ctx, `SELECT data FROM `+qualified(table).Sanitize()+` WHERE parent_id=$1`+condition+` ORDER BY id`, p.Problem.ID.String())
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return out, err
			}
			switch table {
			case "problem.revisions":
				var r legacyRevision
				if err := json.Unmarshal(raw, &r); err != nil {
					return out, err
				}
				r.CreatedBy = model.actor(r.CreatedBy)
				out.Revisions = append(out.Revisions, r)
			case "problem.drafts":
				var d legacyDraft
				if err := json.Unmarshal(raw, &d); err != nil {
					return out, err
				}
				d.UpdatedBy = model.actor(d.UpdatedBy)
				out.Drafts = append(out.Drafts, d)
			case "problem.testdata":
				var d problem.TestDataRevision
				if err := json.Unmarshal(raw, &d); err != nil {
					return out, err
				}
				d.CreatedBy = model.actor(d.CreatedBy)
				out.Testdata = append(out.Testdata, d)
			case "problem.grants":
				var g problem.Grant
				if err := json.Unmarshal(raw, &g); err != nil {
					return out, err
				}
				if g.Subject == "team" {
					g.Subject = problem.SubjectDomain
				}
				if g.Subject != problem.SubjectUser && g.Subject != problem.SubjectDomain {
					continue
				}
				if g.Permission == problem.PermissionManage {
					if g.Effect == problem.EffectDeny {
						g.Permission = problem.PermissionView
					} else {
						g.Permission = problem.PermissionEdit
					}
				}
				g.CreatedBy = model.actor(g.CreatedBy)
				if g.Subject == problem.SubjectUser {
					g.SubjectID = model.actor(g.SubjectID)
				}
				out.Grants = append(out.Grants, g)
			}
		}
		if err := rows.Err(); err != nil {
			return out, err
		}
		rows.Close()
	}
	changes, err := src.Query(ctx, `SELECT change_id,entity_id,before_data,after_data,actor_id,reason,occurred_at FROM audit.row_history WHERE table_name='problem.grants' AND parent_id=$1 ORDER BY id DESC`, p.Problem.ID.String())
	if err != nil {
		return out, err
	}
	for changes.Next() {
		var change legacyACLChange
		var row legacyACLRow
		var before, after []byte
		if err := changes.Scan(&change.ID, &row.ID, &before, &after, &change.Actor, &change.Reason, &change.At); err != nil {
			changes.Close()
			return out, err
		}
		if len(before) > 0 {
			var g problem.Grant
			if err := json.Unmarshal(before, &g); err != nil {
				changes.Close()
				return out, err
			}
			g.CreatedBy = model.actor(g.CreatedBy)
			if g.Subject == problem.SubjectUser {
				g.SubjectID = model.actor(g.SubjectID)
			}
			row.Before = normalizeLegacyGrant(g)
		}
		if len(after) > 0 {
			var g problem.Grant
			if err := json.Unmarshal(after, &g); err != nil {
				changes.Close()
				return out, err
			}
			g.CreatedBy = model.actor(g.CreatedBy)
			if g.Subject == problem.SubjectUser {
				g.SubjectID = model.actor(g.SubjectID)
			}
			row.After = normalizeLegacyGrant(g)
		}
		change.Actor = model.actor(change.Actor)
		if len(out.ACLChanges) > 0 && out.ACLChanges[len(out.ACLChanges)-1].ID == change.ID {
			i := len(out.ACLChanges) - 1
			out.ACLChanges[i].Rows = append(out.ACLChanges[i].Rows, row)
		} else {
			change.Rows = []legacyACLRow{row}
			out.ACLChanges = append(out.ACLChanges, change)
		}
	}
	if err := changes.Err(); err != nil {
		changes.Close()
		return out, err
	}
	changes.Close()
	rows, err := src.Query(ctx, `SELECT id,revision_no,operation_id,action,actor_id,reason,created_at FROM storage.problem_file_revisions WHERE problem_slug=$1 ORDER BY revision_no`, p.Problem.Slug)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var f legacyFileManifest
		if err := rows.Scan(&f.ID, &f.Revision, &f.Operation, &f.Action, &f.Actor, &f.Reason, &f.CreatedAt); err != nil {
			return out, err
		}
		f.Actor = model.actor(f.Actor)
		out.Files = append(out.Files, f)
	}
	rows.Close()
	if len(out.Revisions) == 0 {
		return out, fmt.Errorf("problem %s has no revisions", p.Problem.ID)
	}
	refs := map[uuid.UUID]bool{}
	check := func(value any) error { return checkObjectReferences(value, model.Files, refs) }
	for _, r := range out.Revisions {
		if _, ok := model.Users[r.CreatedBy]; r.CreatedBy != uuid.Nil && !ok {
			return out, fmt.Errorf("problem %s has an unknown revision actor %s", p.Problem.ID, r.CreatedBy)
		}
		if err := check(r); err != nil {
			return out, err
		}
	}
	for _, d := range out.Drafts {
		if err := check(d); err != nil {
			return out, err
		}
	}
	for _, d := range out.Testdata {
		if err := check(d); err != nil {
			return out, err
		}
	}
	for _, g := range out.Grants {
		if g.Subject == problem.SubjectUser {
			if _, ok := model.Users[g.SubjectID]; !ok {
				return out, fmt.Errorf("problem %s has an unknown ACL user", p.Problem.ID)
			}
		} else if !model.Domains[g.SubjectID] {
			return out, fmt.Errorf("problem %s has an unknown ACL domain", p.Problem.ID)
		}
	}
	return out, nil
}
func checkObjectReferences(value any, files map[uuid.UUID]bool, seen map[uuid.UUID]bool) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return err
	}
	var walk func(any) error
	walk = func(value any) error {
		switch v := value.(type) {
		case map[string]any:
			for key, child := range v {
				if key == "fileId" || key == "pdfFileId" {
					if text, ok := child.(string); ok && text != "" && text != uuid.Nil.String() {
						id, err := uuid.Parse(text)
						if err != nil || !files[id] {
							return fmt.Errorf("file reference %s is unavailable", text)
						}
						seen[id] = true
					}
				}
				if err := walk(child); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range v {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(root)
}
func normalizeProfile(value any) any {
	switch v := value.(type) {
	case map[string]any:
		delete(v, "profileVisibility")
		delete(v, "personalDomainId")
		for k, child := range v {
			v[k] = normalizeProfile(child)
		}
	case []any:
		for i := range v {
			v[i] = normalizeProfile(v[i])
		}
	}
	return value
}
func removePersonalDomain(value any, model *legacyModel) any {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if key == "domainId" {
				if text, ok := child.(string); ok {
					id, err := uuid.Parse(text)
					if err == nil && !model.Domains[id] {
						if _, ok := model.Users[id]; ok {
							v[key] = uuid.Nil.String()
						}
					}
				}
			} else {
				v[key] = removePersonalDomain(child, model)
			}
		}
	case []any:
		for i := range v {
			v[i] = removePersonalDomain(v[i], model)
		}
	}
	return value
}
func sourceJSON(value any) map[string]any {
	switch v := value.(type) {
	case map[string]any:
		return v
	case []byte:
		var out map[string]any
		_ = json.Unmarshal(v, &out)
		return out
	case string:
		var out map[string]any
		_ = json.Unmarshal([]byte(v), &out)
		return out
	}
	return nil
}
func domainIsPersonal(id uuid.UUID, model *legacyModel) bool {
	_, user := model.Users[id]
	return user && !model.Domains[id]
}

func normalizeLegacyGrant(g problem.Grant) *problem.Grant {
	if g.Subject == "team" {
		g.Subject = problem.SubjectDomain
	}
	if g.Subject != problem.SubjectUser && g.Subject != problem.SubjectDomain {
		return nil
	}
	if g.Permission == problem.PermissionManage {
		if g.Effect == problem.EffectDeny {
			g.Permission = problem.PermissionView
		} else {
			g.Permission = problem.PermissionEdit
		}
	}
	return &g
}
