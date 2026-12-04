package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

func (s *Service) databaseBanks() ([]Bank, error) {
	rows, err := s.db.Query(`SELECT data FROM problem.banks WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Bank{}
	for rows.Next() {
		var raw []byte
		var b Bank
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsPrimary != out[j].IsPrimary {
			return out[i].IsPrimary
		}
		return out[i].Slug < out[j].Slug
	})
	return out, rows.Err()
}
func (s *Service) databaseTypes() ([]TypeDefinition, error) {
	rows, err := s.db.Query(`SELECT data FROM problem.types WHERE deleted_at IS NULL ORDER BY (data->>'ordinal')::int,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TypeDefinition{}
	for rows.Next() {
		var raw []byte
		var v typeRow
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		out = append(out, v.Definition)
	}
	return out, rows.Err()
}
func (s *Service) databaseTags(query string, limit, offset int) ([]Tag, error) {
	rows, err := s.db.Query(`WITH usage AS (
 SELECT lower(tag) name,count(*) uses FROM problem.problems p JOIN problem.revisions r ON r.id=p.published_revision_id JOIN problem.content_versions c ON c.id=r.content_id,
 jsonb_array_elements_text(COALESCE(NULLIF(c.summary->'metadata'->'meta'->'tagNames','null'::jsonb),'[]'::jsonb)) tag WHERE p.deleted_at IS NULL GROUP BY lower(tag))
 SELECT t.data->>'id',t.data->>'name',COALESCE(u.uses,0) FROM problem.tags t LEFT JOIN usage u ON u.name=t.id
 WHERE t.deleted_at IS NULL AND strpos(lower(t.data->>'name'),$1)>0 ORDER BY COALESCE(u.uses,0) DESC,t.data->>'name' COLLATE "C" LIMIT NULLIF($2,0) OFFSET $3`, strings.ToLower(strings.TrimSpace(query)), limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Tag{}
	for rows.Next() {
		var t Tag
		if err := rows.Scan(&t.ID, &t.Name, &t.UsageCount); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

type directoryQuery struct {
	args  []any
	where []string
}

func (q *directoryQuery) param(v any) string {
	q.args = append(q.args, v)
	return fmt.Sprintf("$%d", len(q.args))
}
func directoryCandidates(f ListFilter, slug string) directoryQuery {
	q := directoryQuery{where: []string{"p.deleted_at IS NULL"}}
	if len(f.ProblemIDs) > 0 {
		ids := make([]string, len(f.ProblemIDs))
		for i := range f.ProblemIDs {
			ids[i] = f.ProblemIDs[i].String()
		}
		q.where = append(q.where, "p.id=ANY("+q.param(ids)+"::uuid[])")
	} else if f.ProblemIDs != nil {
		q.where = append(q.where, "false")
	}
	if slug != "" {
		q.where = append(q.where, "p.slug="+q.param(strings.ToLower(strings.TrimSpace(slug))))
	}
	if f.OwnerID != uuid.Nil {
		q.where = append(q.where, "p.owner_id="+q.param(f.OwnerID))
	}
	banks := []string{}
	for _, b := range f.BankIDs {
		banks = append(banks, b.String())
	}
	if len(banks) == 0 && f.BankID != uuid.Nil {
		banks = append(banks, f.BankID.String())
	}
	if len(banks) > 0 {
		q.where = append(q.where, "p.bank_id=ANY("+q.param(banks)+"::text[])")
	}
	if f.TeamID != nil {
		q.where = append(q.where, `EXISTS(SELECT 1 FROM problem.acl_entries a WHERE a.revision_id=p.acl_revision_id AND a.team_id=`+q.param(f.TeamID.String())+` AND a.effect='allow' AND (a.expires_at IS NULL OR a.expires_at>CURRENT_TIMESTAMP))`)
	}
	return q
}

// One SQL authority for directories, details, editor bootstrap and explicit
// denial checks. Matching membership is evaluated in this statement's snapshot.
func (s *Service) directoryRights(actor uuid.UUID, q directoryQuery) (string, []any) {
	return s.directoryRightsCatalog(actor, q, false)
}

func (s *Service) directoryRightsCatalog(actor uuid.UUID, q directoryQuery, catalog bool) (string, []any) {
	who := q.param(actor)
	catalogColumn := ""
	if catalog {
		catalogColumn = "," + teamModel.CatalogViewSQL("(SELECT id FROM viewer)", teamModel.PermProblemViewAll) + " catalog_view"
	}
	prefix := `WITH viewer AS (SELECT ` + who + `::uuid id,EXISTS(SELECT 1 FROM auth.users WHERE id=` + who + ` AND is_active) active,EXISTS(SELECT 1 FROM auth.users WHERE id=` + who + ` AND is_active AND role='admin') admin),
	 viewer_roles AS MATERIALIZED(SELECT m.parent_id team_id,m.data#>>'{}' role FROM team.members m JOIN team.teams t ON t.id=m.parent_id AND t.deleted_at IS NULL CROSS JOIN viewer v WHERE m.id=v.id::text AND m.deleted_at IS NULL AND v.active AND NOT EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL)),
 candidates AS NOT MATERIALIZED (SELECT p.* FROM problem.problems p WHERE ` + strings.Join(q.where, " AND ") + `),
 rights AS NOT MATERIALIZED (SELECT p.*,v.admin,
 (v.active AND (v.admin OR p.owner_id=v.id)) owner,
 (v.active AND (v.admin OR p.owner_id=v.id OR COALESCE(g.view_allow,false) AND NOT COALESCE(g.view_deny,false))) can_view,
 (v.active AND (v.admin OR p.owner_id=v.id OR COALESCE(g.edit_allow,false) AND NOT COALESCE(g.view_deny,false) AND NOT COALESCE(g.edit_deny,false))) can_edit,
 (v.active AND NOT(v.admin OR p.owner_id=v.id) AND COALESCE(g.view_deny,false)) explicitly_denied,
 COALESCE(g.shared,false) shared,
 COALESCE(g.site_allow,false) AND NOT COALESCE(g.site_deny,false) sitewide,COALESCE(g.site_deny,false) site_denied
	` + catalogColumn + `
 FROM candidates p CROSS JOIN viewer v
 LEFT JOIN LATERAL(SELECT
 bool_or(a.effect='allow') view_allow,bool_or(a.effect='allow' AND a.permission='edit') edit_allow,
 bool_or(a.effect='deny' AND a.permission='view') view_deny,bool_or(a.effect='deny' AND a.permission='edit') edit_deny,
	 bool_or(a.effect='allow' AND (a.user_id IS NOT NULL OR a.team_id IS NOT NULL)) shared,
	 bool_or(a.effect='allow' AND a.sitewide) site_allow,
	 bool_or(a.effect='deny' AND a.permission='view' AND a.sitewide) site_deny
	 FROM problem.acl_entries a LEFT JOIN viewer_roles m ON m.team_id=a.team_id
 WHERE a.revision_id=p.acl_revision_id AND (a.expires_at IS NULL OR a.expires_at>CURRENT_TIMESTAMP) AND
	 (a.user_id=v.id OR a.sitewide OR m.team_id IS NOT NULL AND(cardinality(a.team_roles)=0 OR m.role=ANY(a.team_roles))))g ON true)`
	return prefix, q.args
}
func (s *Service) directoryVisible(actor uuid.UUID, f ListFilter, slug string, catalog bool) (string, []any, error) {
	q := directoryCandidates(f, slug)
	prefix, args := s.directoryRightsCatalog(actor, q, catalog)
	q.args = args
	canView := "p.can_view"
	if catalog {
		canView = "(p.can_view OR p.catalog_view)"
	}
	prefix += `, selected AS NOT MATERIALIZED(SELECT p.*,CASE WHEN p.can_edit THEN p.current_revision_id ELSE p.published_revision_id END revision_id FROM rights p WHERE ` + canView + `), visible AS NOT MATERIALIZED(SELECT p.* FROM selected p`
	if f.Q != "" || f.Difficulty != 0 || len(f.Tags) > 0 {
		prefix += ` JOIN problem.revisions r ON r.id=p.revision_id JOIN problem.content_versions c ON c.id=r.content_id`
	}
	prefix += ` WHERE p.revision_id IS NOT NULL`
	if slug == "" {
		scope := q.param(f.Scope)
		defaultScope := `(p.admin OR p.sitewide)`
		if catalog {
			defaultScope = `(p.admin OR p.sitewide OR p.catalog_view)`
		}
		prefix += ` AND (` + scope + `='all' OR ` + scope + `='owned' AND p.owner_id=` + q.param(actor) + ` OR ` + scope + `='shared' AND p.shared AND p.owner_id<>` + q.param(actor) + ` OR ` + scope + `='public' AND p.sitewide OR ` + scope + `='' AND ` + defaultScope + `)`
	}
	if f.Q != "" {
		v := q.param(strings.ToLower(strings.TrimSpace(f.Q)))
		prefix += ` AND(strpos(lower(p.slug),` + v + `)>0 OR EXISTS(SELECT 1 FROM jsonb_array_elements(c.summary->'branches') b WHERE strpos(lower(b->>'title'),` + v + `)>0) OR EXISTS(SELECT 1 FROM jsonb_array_elements_text(c.summary->'metadata'->'meta'->'tagNames') t WHERE strpos(lower(t),` + v + `)>0))`
	}
	if f.Difficulty != 0 {
		prefix += ` AND (c.summary->'metadata'->'meta'->>'difficulty')::int=` + q.param(f.Difficulty)
	}
	for _, t := range f.Tags {
		prefix += ` AND EXISTS(SELECT 1 FROM jsonb_array_elements_text(c.summary->'metadata'->'meta'->'tagNames') t WHERE lower(t)=` + q.param(strings.ToLower(t)) + `)`
	}
	prefix += `)`
	return prefix, q.args, nil
}

func (s *Service) databasePermission(actor uuid.UUID, slug string, permission Permission) bool {
	prefix, args := s.directoryRights(actor, directoryCandidates(ListFilter{}, slug))
	field := "can_view"
	if permission == PermissionEdit {
		field = "can_edit"
	} else if permission == PermissionManage {
		field = "owner"
	}
	var allowed bool
	err := s.db.QueryRow(prefix+` SELECT `+field+` FROM rights`, args...).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		panic(err)
	}
	return allowed
}

func (s *Service) databaseTestdataDownloadPermission(actor uuid.UUID, slug string) bool {
	return s.databaseTestdataDownloadPermissionOn(s.db, actor, slug)
}

type problemQueryRower interface {
	QueryRow(string, ...any) *sql.Row
}

func (s *Service) databaseTestdataDownloadPermissionOn(query problemQueryRower, actor uuid.UUID, slug string) bool {
	q := directoryCandidates(ListFilter{}, slug)
	prefix, args := s.directoryRights(actor, q)
	var allowed bool
	err := query.QueryRow(prefix+` SELECT r.can_edit OR (COALESCE(a.testdata_downloads_enabled,false) AND r.can_view) FROM rights r LEFT JOIN problem.acl_revisions a ON a.id=r.acl_revision_id`, args...).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		panic(err)
	}
	return allowed
}

func (s *Service) databaseTestdataDownloadPermissionByIDOn(query problemQueryRower, actor, problemID uuid.UUID) bool {
	prefix, args := s.directoryRights(actor, directoryCandidates(ListFilter{ProblemIDs: []uuid.UUID{problemID}}, ""))
	var allowed bool
	err := query.QueryRow(prefix+` SELECT r.can_edit OR (COALESCE(a.testdata_downloads_enabled,false) AND r.can_view) FROM rights r LEFT JOIN problem.acl_revisions a ON a.id=r.acl_revision_id`, args...).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		panic(err)
	}
	return allowed
}

// CanDownloadBoundFile checks edit access against the problem currently bound
// to a testdata/problem_file row. expectedSlug ties the check to the record
// already loaded by the caller, so a concurrent rename/rebind cannot transfer
// its authority to a different problem that reuses the old slug.
func (s *Service) CanDownloadBoundFile(actor, fileID uuid.UUID, expectedSlug string) bool {
	if s.db != nil {
		q := directoryQuery{where: []string{"p.deleted_at IS NULL"}}
		file := q.param(fileID)
		expected := q.param(strings.ToLower(strings.TrimSpace(expectedSlug)))
		q.where = append(q.where, "p.slug=(SELECT f.problem_slug FROM storage.files f WHERE f.id="+file+" AND f.category IN ('testdata','problem_file') AND f.deleted_at IS NULL AND f.problem_slug="+expected+")")
		prefix, args := s.directoryRights(actor, q)
		var allowed bool
		err := s.db.QueryRow(prefix+` SELECT can_edit FROM rights`, args...).Scan(&allowed)
		if errors.Is(err, sql.ErrNoRows) {
			return false
		}
		if err != nil {
			panic(err)
		}
		return allowed
	}
	// In-memory fixtures have no storage.files table. Their FileRecord binding
	// is supplied by the caller and still must name a live, editable problem.
	if expectedSlug == "" {
		return false
	}
	return s.Can(actor, expectedSlug, PermissionEdit)
}

func (s *Service) ExplicitlyDenied(actor uuid.UUID, slug string) bool {
	if actor == uuid.Nil {
		return true
	}
	if s.db != nil {
		prefix, args := s.directoryRights(actor, directoryCandidates(ListFilter{}, slug))
		var denied bool
		err := s.db.QueryRow(prefix+` SELECT explicitly_denied FROM rights`, args...).Scan(&denied)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			panic(err)
		}
		return denied
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	return p == nil || s.explicitDenialLocked(actor, p, PermissionView)
}

func summaryDocument(d contentDocument) contentDocument {
	d.TypeConfig = map[string]any{}
	d.Branches = append([]LocalizedContent{}, d.Branches...)
	for i, b := range d.Branches {
		d.Branches[i] = LocalizedContent{Branch: b.Branch, Language: b.Language, Title: b.Title}
	}
	d.Metadata = cloneMetadata(d.Metadata)
	if d.Metadata != nil {
		for i := range d.Metadata.Languages {
			d.Metadata.Languages[i].Template = ""
		}
	}
	return d
}
func (s *Service) databaseProblemPage(actor uuid.UUID, f ListFilter, page, pageSize int) ([]ProblemSummary, int, error) {
	return s.databaseProblemPageWithCatalog(actor, f, page, pageSize, false)
}

func (s *Service) databaseProblemPageWithCatalog(actor uuid.UUID, f ListFilter, page, pageSize int, catalog bool) ([]ProblemSummary, int, error) {
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	items, total, err := s.databaseProblemPageTxCatalog(context.Background(), tx, actor, f, page, pageSize, catalog)
	if err != nil {
		return nil, 0, err
	}
	if err = tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func (s *Service) databaseProblemPageTx(ctx context.Context, tx *sql.Tx, actor uuid.UUID, f ListFilter, page, pageSize int) ([]ProblemSummary, int, error) {
	return s.databaseProblemPageTxCatalog(ctx, tx, actor, f, page, pageSize, false)
}

func (s *Service) databaseProblemPageTxCatalog(ctx context.Context, tx *sql.Tx, actor uuid.UUID, f ListFilter, page, pageSize int, catalog bool) ([]ProblemSummary, int, error) {
	prefix, args, err := s.directoryVisible(actor, f, "", catalog)
	if err != nil {
		return nil, 0, err
	}
	q := directoryQuery{args: args}
	limit, offset := q.param(pageSize), q.param((page-1)*pageSize)
	order := `slug COLLATE "C"`
	if len(f.ProblemIDs) > 0 {
		ids := make([]string, len(f.ProblemIDs))
		for i := range f.ProblemIDs {
			ids[i] = f.ProblemIDs[i].String()
		}
		order = `array_position(` + q.param(ids) + `::uuid[],id)`
	}
	outerOrder := `record.slug COLLATE "C"`
	if len(f.ProblemIDs) > 0 {
		outerOrder = `array_position(` + q.param(func() []string {
			out := make([]string, len(f.ProblemIDs))
			for i := range f.ProblemIDs {
				out[i] = f.ProblemIDs[i].String()
			}
			return out
		}()) + `::uuid[],record.problem_id)`
	}
	statement := prefix + `, matches AS MATERIALIZED(SELECT * FROM visible), page AS(SELECT * FROM matches ORDER BY ` + order + ` LIMIT NULLIF(` + limit + `,0) OFFSET ` + offset + `)
 SELECT total.n,record.problem,record.revision,record.bank,record.access FROM (SELECT count(*) n FROM matches)total LEFT JOIN LATERAL(
	 SELECT p.slug,p.id problem_id,jsonb_build_object('id',p.id,'slug',p.slug,'ownerId',p.owner_id,'bankId',p.bank_id,'currentRevisionId',r.id,'publishedRevisionId',p.published_revision_id,'createdAt',p.created_at,'updatedAt',p.updated_at) problem,
 c.summary||jsonb_build_object('id',r.id,'problemId',p.id,'revisionNo',r.revision_no,'state',r.state,'createdBy',r.created_by,'createdAt',r.created_at,'publishedAt',r.published_at) revision,b.data bank,
	 CASE WHEN p.admin THEN jsonb_build_object('sitewide',p.sitewide,'teams',CASE WHEN p.site_denied THEN '[]'::jsonb ELSE COALESCE((SELECT jsonb_agg(DISTINCT team_id) FROM problem.acl_entries a WHERE a.revision_id=p.acl_revision_id AND a.effect='allow' AND a.team_id IS NOT NULL AND(a.expires_at IS NULL OR a.expires_at>CURRENT_TIMESTAMP)),'[]') END,
 'userCount',CASE WHEN p.site_denied THEN 0 ELSE (SELECT count(DISTINCT user_id) FROM problem.acl_entries a WHERE a.revision_id=p.acl_revision_id AND a.effect='allow' AND a.user_id<>p.owner_id AND(a.expires_at IS NULL OR a.expires_at>CURRENT_TIMESTAMP)) END,
 'hasDenials',EXISTS(SELECT 1 FROM problem.acl_entries a WHERE a.revision_id=p.acl_revision_id AND a.effect='deny' AND(a.expires_at IS NULL OR a.expires_at>CURRENT_TIMESTAMP))) ELSE NULL END access
	 FROM page p JOIN problem.revisions r ON r.id=p.revision_id JOIN problem.content_versions c ON c.id=r.content_id LEFT JOIN problem.banks b ON b.id=p.bank_id)record ON true ORDER BY ` + outerOrder
	rows, err := tx.QueryContext(ctx, statement, q.args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out, total := []ProblemSummary{}, 0
	for rows.Next() {
		var pr, rr, br, ar []byte
		if err := rows.Scan(&total, &pr, &rr, &br, &ar); err != nil {
			return nil, 0, err
		}
		if len(pr) == 0 {
			continue
		}
		item, err := decodeSummary(pr, rr, br)
		if err != nil {
			return nil, 0, err
		}
		if len(ar) > 0 {
			if err := json.Unmarshal(ar, &item.AccessSummary); err != nil {
				return nil, 0, err
			}
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	rows.Close()
	return out, total, nil
}
func decodeSummary(problemRaw, revisionRaw, bankRaw []byte) (ProblemSummary, error) {
	var out ProblemSummary
	var doc contentDocument
	if err := json.Unmarshal(problemRaw, &out.Problem); err != nil {
		return out, err
	}
	if err := json.Unmarshal(revisionRaw, &out.CurrentRevision); err != nil {
		return out, err
	}
	if err := json.Unmarshal(revisionRaw, &doc); err != nil {
		return out, err
	}
	doc.apply(&out.CurrentRevision)
	if len(bankRaw) > 0 {
		if err := json.Unmarshal(bankRaw, &out.Bank); err != nil {
			return out, err
		}
	}
	if doc.Metadata != nil {
		out.Tags = append([]string{}, doc.Metadata.Meta.TagNames...)
		out.Difficulty = doc.Metadata.Meta.Difficulty
		out.Languages = doc.Metadata.Languages
	}
	return out, nil
}
func (s *Service) databaseProblemDirectory(actor uuid.UUID, filters ...ListFilter) ([]ProblemSummary, error) {
	f := ListFilter{}
	if len(filters) > 0 {
		f = filters[0]
	}
	out, _, err := s.databaseProblemPage(actor, f, 1, 0)
	return out, err
}
func (s *Service) ListProblemPage(actor uuid.UUID, f ListFilter, page, pageSize int) ([]ProblemSummary, int, error) {
	if s.db != nil {
		return s.databaseProblemPage(actor, f, page, pageSize)
	}
	all := s.ListProblems(actor, f)
	total := len(all)
	start := min((page-1)*pageSize, total)
	return all[start:min(start+pageSize, total)], total, nil
}

// ListProblemPageCatalog is the paged directory counterpart for actors with
// the site catalog-view permission. SQL visibility and permission facts are
// evaluated in the same repeatable-read snapshot.
func (s *Service) ListProblemPageCatalog(actor uuid.UUID, f ListFilter, page, pageSize int) ([]ProblemSummary, int, error) {
	if s.db != nil {
		return s.databaseProblemPageWithCatalog(actor, f, page, pageSize, true)
	}
	all := s.listProblems(actor, true, f)
	total := len(all)
	start := min((page-1)*pageSize, total)
	return all[start:min(start+pageSize, total)], total, nil
}

// ListProblemSetPage projects only the ordered immutable UUID membership of a set revision.
func (s *Service) ListProblemSetPage(ctx context.Context, tx *sql.Tx, actor, setID uuid.UUID, version, page, pageSize int) ([]ProblemSummary, int, error) {
	if s.db == nil {
		return nil, 0, errors.New("problem set directory requires database")
	}
	rows, err := tx.QueryContext(ctx, `SELECT problem_id FROM problem.set_revision_entries WHERE set_id=$1 AND version=$2 ORDER BY ordinal`, setID, version)
	if err != nil {
		return nil, 0, err
	}
	ids := make([]uuid.UUID, 0, 500)
	for rows.Next() {
		var id uuid.UUID
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()
	return s.databaseProblemPageTx(ctx, tx, actor, ListFilter{ProblemIDs: ids, Scope: "all"}, page, pageSize)
}
