package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/domain"
)

func (s *Service) databaseBanks() ([]Bank, error) {
	rows, err := s.db.Query(`SELECT data FROM problem.banks WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	banks := []Bank{}
	for rows.Next() {
		var raw []byte
		var bank Bank
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &bank); err != nil {
			return nil, err
		}
		banks = append(banks, bank)
	}
	sort.Slice(banks, func(i, j int) bool {
		if banks[i].IsPrimary != banks[j].IsPrimary {
			return banks[i].IsPrimary
		}
		return banks[i].Slug < banks[j].Slug
	})
	return banks, rows.Err()
}

func (s *Service) databaseTags(query string, limit int) ([]Tag, error) {
	if limit < 0 {
		limit = 0
	}
	rows, err := s.db.Query(`
		WITH usage AS (
			SELECT lower(name) AS name, count(*) AS uses
			FROM problem.problems p,
			     jsonb_array_elements_text(COALESCE(NULLIF(p.data->'meta'->'tagNames', 'null'::jsonb), '[]'::jsonb)) AS name
			WHERE p.deleted_at IS NULL AND p.data->'problem'->>'deletedAt' IS NULL
			GROUP BY lower(name)
		)
		SELECT t.data->>'id', t.data->>'name', COALESCE(usage.uses, 0)
		FROM problem.tags t LEFT JOIN usage ON usage.name = t.id
		WHERE t.deleted_at IS NULL AND strpos(lower(t.data->>'name'), $1) > 0
		ORDER BY COALESCE(usage.uses, 0) DESC, t.data->>'name' COLLATE "C"
		LIMIT NULLIF($2, 0)`, strings.ToLower(strings.TrimSpace(query)), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []Tag{}
	for rows.Next() {
		var tag Tag
		if err := rows.Scan(&tag.ID, &tag.Name, &tag.UsageCount); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

// Directory filters and pagination run before any problem JSON is decoded.
// Permission facts are scoped to this read; no state survives the request.
type directoryQuery struct {
	args  []any
	where []string
}

func (q *directoryQuery) param(v any) string {
	q.args = append(q.args, v)
	return fmt.Sprintf("$%d", len(q.args))
}
func directoryCandidates(f ListFilter, slug string) directoryQuery {
	q := directoryQuery{where: []string{"p.deleted_at IS NULL", "p.data->'problem'->>'deletedAt' IS NULL"}}
	if slug != "" {
		q.where = append(q.where, "p.data->'problem'->>'slug'="+q.param(strings.ToLower(strings.TrimSpace(slug))))
	}
	if f.DomainID != nil {
		value := q.param(f.DomainID.String())
		condition := "COALESCE(p.data->'problem'->>'domainId','00000000-0000-0000-0000-000000000000')=" + value
		if *f.DomainID == uuid.Nil {
			condition = "(" + condition + " OR COALESCE((p.data->'problem'->>'isGloballyExposed')::bool,false))"
		}
		q.where = append(q.where, condition)
	}
	if f.OwnerID != uuid.Nil {
		q.where = append(q.where, "p.data->'problem'->>'ownerId'="+q.param(f.OwnerID.String()))
	}
	banks := []string{}
	if len(f.BankIDs) > 0 {
		for _, id := range f.BankIDs {
			banks = append(banks, id.String())
		}
	} else if f.BankID != uuid.Nil {
		banks = append(banks, f.BankID.String())
	}
	if len(banks) == 1 {
		q.where = append(q.where, "p.data->'problem'->>'bankId'="+q.param(banks[0]))
	} else if len(banks) > 1 {
		q.where = append(q.where, "p.data->'problem'->>'bankId'=ANY("+q.param(banks)+"::text[])")
	}
	return q
}
func (s *Service) directoryRights(actor uuid.UUID, q directoryQuery) (string, []any) {
	admin := s.identities != nil && actor != uuid.Nil && s.identities.IsAdmin(actor)
	teams := []string{}
	if !admin && s.identities != nil && actor != uuid.Nil {
		for _, id := range s.identities.TeamIDsForUser(actor) {
			teams = append(teams, id.String())
		}
	}
	who, super, groups := q.param(actor.String()), q.param(admin), q.param(teams)
	privileged := "(" + super + "::bool OR p.data->'problem'->>'ownerId'=" + who + ")"
	prefix := `WITH candidates AS NOT MATERIALIZED (SELECT p.id,p.data FROM problem.problems p WHERE ` + strings.Join(q.where, " AND ") + `),
 rights AS NOT MATERIALIZED (
 SELECT p.id,p.data, ` + privileged + ` AS owner,
 (` + privileged + ` OR COALESCE(g.edit_allow AND NOT g.edit_deny,false)) AS can_edit,
 (` + privileged + ` OR COALESCE(g.view_allow AND NOT g.view_deny,false)) AS can_view
 FROM candidates p LEFT JOIN LATERAL (
  SELECT bool_or(data->>'effect'='allow' AND data->>'permission' IN ('edit','manage')) AS edit_allow,
         bool_or(data->>'effect'='deny' AND data->>'permission' IN ('edit','manage')) AS edit_deny,
         bool_or(data->>'effect'='allow') AS view_allow, bool_or(data->>'effect'='deny') AS view_deny
  FROM problem.grants WHERE parent_id=p.id AND deleted_at IS NULL
   AND NOT ` + privileged + `
   AND data->>'permission' IN ('view','edit','manage')
   AND (data->>'expiresAt' IS NULL OR (data->>'expiresAt')::timestamptz>CURRENT_TIMESTAMP)
   AND ((data->>'subjectKind'='user' AND data->>'subjectId'=` + who + `) OR
        (data->>'subjectKind'='team' AND data->>'subjectId'=ANY(` + groups + `::text[])))
 ) g ON true
 )`
	return prefix, q.args
}
func (s *Service) directoryVisible(actor uuid.UUID, f ListFilter, slug string) (string, []any, error) {
	q := directoryCandidates(f, slug)
	// Resolve each candidate domain once, before opening the row transaction.
	// This also supports deployments with a single database connection.
	allowed := []string{}
	if s.domains != nil {
		rows, err := s.db.Query("SELECT DISTINCT COALESCE(p.data->'problem'->>'domainId','00000000-0000-0000-0000-000000000000') FROM problem.problems p WHERE "+strings.Join(q.where, " AND "), q.args...)
		if err != nil {
			return "", nil, err
		}
		ids := []uuid.UUID{}
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return "", nil, err
			}
			id, err := uuid.Parse(raw)
			if err != nil {
				rows.Close()
				return "", nil, err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", nil, err
		}
		for _, id := range ids {
			if id != uuid.Nil && s.domains.Authorized(actor, id, domain.PermProblemView) {
				allowed = append(allowed, id.String())
			}
		}
	}
	prefix, args := s.directoryRights(actor, q)
	q.args = args
	unrestricted, domains := q.param(s.domains == nil), q.param(allowed)
	publicVisibility := "revision->>'visibility'='public'"
	if slug != "" {
		publicVisibility = "revision->>'visibility' IN ('public','unlisted')"
	}
	prefix += `, selected AS NOT MATERIALIZED (
 SELECT p.*, r.id AS revision_id, r.data AS revision,
 CASE WHEN p.can_edit THEN jsonb_build_object('meta',p.data->'meta','languages',p.data->'problem'->'languages')
 ELSE COALESCE(NULLIF(r.data->'metadata','null'::jsonb),
   CASE WHEN p.data->'publishedBaseline'->>'revisionId'=r.id THEN NULLIF(p.data->'publishedBaseline'->'metadata','null'::jsonb) END,
   jsonb_build_object('meta',p.data->'meta','languages',p.data->'problem'->'languages')) END AS metadata
 FROM rights p JOIN problem.revisions r ON r.parent_id=p.id AND r.deleted_at IS NULL
 AND r.id=CASE WHEN p.can_edit THEN p.data->'problem'->>'currentRevisionId' ELSE
 (SELECT id FROM problem.revisions WHERE parent_id=p.id AND deleted_at IS NULL AND data->>'state'='active' AND data->>'publishedAt' IS NOT NULL ORDER BY (data->>'revisionNo')::int DESC LIMIT 1) END
 ), visible AS NOT MATERIALIZED (
 SELECT * FROM selected WHERE (
  (` + publicVisibility + ` AND (` + unrestricted + `::bool OR COALESCE((data->'problem'->>'isGloballyExposed')::bool,false)
   OR COALESCE(data->'problem'->>'domainId','00000000-0000-0000-0000-000000000000')='00000000-0000-0000-0000-000000000000'
   OR data->'problem'->>'domainId'=ANY(` + domains + `::text[])))
  OR (NOT (` + publicVisibility + `) AND can_view))`
	if f.Visibility != "" {
		prefix += " AND revision->>'visibility'=" + q.param(f.Visibility)
	}
	if f.Difficulty != 0 {
		prefix += " AND COALESCE((metadata->'meta'->>'difficulty')::int,0)=" + q.param(int(f.Difficulty))
	}
	for _, tag := range f.Tags {
		prefix += " AND EXISTS (SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(metadata->'meta'->'tagNames','null'::jsonb),'[]')) t(name) WHERE lower(name)=" + q.param(strings.ToLower(strings.TrimSpace(tag))) + ")"
	}
	if text := strings.ToLower(strings.TrimSpace(f.Q)); text != "" {
		value := q.param(text)
		prefix += ` AND (strpos(lower(data->'problem'->>'slug'),` + value + `)>0
   OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(metadata->'meta'->'tagNames','null'::jsonb),'[]')) t(name) WHERE strpos(lower(name),` + value + `)>0)
   OR EXISTS (SELECT 1 FROM jsonb_array_elements(revision->'branches') b WHERE strpos(lower(b->>'title'),` + value + `)>0))`
	}
	return prefix + ")", q.args, nil
}

func decodeDirectorySummary(rawProblem, rawRevision, rawBank, rawMeta []byte) (ProblemSummary, error) {
	var p problemRow
	var r revisionRow
	var bank Bank
	var meta revisionMetadata
	for _, entry := range []struct {
		raw  []byte
		into any
	}{{rawProblem, &p}, {rawRevision, &r}, {rawBank, &bank}, {rawMeta, &meta}} {
		if err := json.Unmarshal(entry.raw, entry.into); err != nil {
			return ProblemSummary{}, err
		}
	}
	result := ProblemSummary{Problem: p.Problem, Bank: bank, CurrentRevision: r.Revision}
	result.CurrentRevisionID = r.ID
	result.Tags = append([]string{}, meta.Meta.TagNames...)
	result.Difficulty = meta.Meta.Difficulty
	result.MetaUpdatedBy, result.MetaUpdatedAt = meta.Meta.UpdatedBy, meta.Meta.UpdatedAt
	result.Languages = meta.Languages
	return result, nil
}
func (s *Service) databaseProblemPage(actor uuid.UUID, f ListFilter, page, pageSize int) ([]ProblemSummary, int, error) {
	prefix, args, err := s.directoryVisible(actor, f, "")
	if err != nil {
		return nil, 0, err
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	offset := int64(0)
	if pageSize > 0 && page > 1 {
		if int64(page-1) > int64(^uint64(0)>>1)/int64(pageSize) {
			offset = int64(^uint64(0) >> 1)
		} else {
			offset = int64(page-1) * int64(pageSize)
		}
	}
	statement, args := directoryPageStatement(prefix, args, pageSize, offset)
	rows, err := tx.Query(statement, args...)
	if err != nil {
		return nil, 0, err
	}
	var total int

	items := []ProblemSummary{}
	for rows.Next() {
		var p, r, b, m []byte
		if err := rows.Scan(&total, &p, &r, &b, &m); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if p == nil {
			continue
		}
		item, err := decodeDirectorySummary(p, r, b, m)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		for i := range item.Languages {
			item.Languages[i].Template = ""
		}
		items = append(items, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, 0, err
	}
	if err = tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// Share only matching keys between count and page. Full revision JSON is read
// for page keys after LIMIT, never materialized for the entire catalog.
func directoryPageStatement(prefix string, args []any, pageSize int, offset int64) (string, []any) {
	q := directoryQuery{args: args}
	limit, skip := q.param(pageSize), q.param(offset)
	statement := prefix + `, matches AS MATERIALIZED (
 SELECT id,revision_id,can_edit,data->'problem'->>'slug' AS slug FROM visible
 ), page_keys AS (
 SELECT * FROM matches ORDER BY slug COLLATE "C" LIMIT NULLIF(` + limit + `,0) OFFSET ` + skip + `
 )
 SELECT totals.total,page.problem,page.revision,page.bank,page.metadata
 FROM (SELECT count(*) AS total FROM matches) totals LEFT JOIN LATERAL (
 SELECT k.slug,p.data-'publishedBaseline' AS problem,
 jsonb_build_object('id',r.id,'problemId',r.data->'problemId','revisionNo',r.data->'revisionNo',
 'visibility',r.data->'visibility','typeCode',r.data->'typeCode','typeConfig','{}'::jsonb,
 'timeLimitMs',r.data->'timeLimitMs','memoryLimitKb',r.data->'memoryLimitKb',
 'state',r.data->'state','createdAt',r.data->'createdAt','createdBy',r.data->'createdBy','publishedAt',r.data->'publishedAt',
 'branches',(SELECT COALESCE(jsonb_agg(jsonb_build_object('branch',b->>'branch','language',b->>'language','title',b->>'title')),'[]') FROM jsonb_array_elements(r.data->'branches') b)) AS revision,
 COALESCE(bank.data,'{}') AS bank,
 CASE WHEN k.can_edit THEN jsonb_build_object('meta',p.data->'meta','languages',p.data->'problem'->'languages')
 ELSE COALESCE(NULLIF(r.data->'metadata','null'::jsonb),
 CASE WHEN p.data->'publishedBaseline'->>'revisionId'=r.id THEN NULLIF(p.data->'publishedBaseline'->'metadata','null'::jsonb) END,
 jsonb_build_object('meta',p.data->'meta','languages',p.data->'problem'->'languages')) END AS metadata
 FROM page_keys k JOIN problem.problems p ON p.parent_id='' AND p.id=k.id AND p.deleted_at IS NULL
 JOIN problem.revisions r ON r.parent_id=k.id AND r.id=k.revision_id AND r.deleted_at IS NULL
 LEFT JOIN problem.banks bank ON bank.parent_id='' AND bank.id=p.data->'problem'->>'bankId' AND bank.deleted_at IS NULL
 ) page ON true ORDER BY page.slug COLLATE "C"`
	return statement, q.args
}

func (s *Service) databaseProblemDirectory(actor uuid.UUID, filters ...ListFilter) ([]ProblemSummary, error) {
	var f ListFilter
	if len(filters) > 0 {
		f = filters[0]
	}
	items, _, err := s.databaseProblemPage(actor, f, 1, 0)
	return items, err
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
		var value typeRow
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		out = append(out, value.Definition)
	}
	return out, rows.Err()
}

// ListProblemPage preserves exact totals while materializing at most one page.
func (s *Service) ListProblemPage(actor uuid.UUID, f ListFilter, page, pageSize int) ([]ProblemSummary, int, error) {
	if s.db != nil {
		return s.databaseProblemPage(actor, f, page, pageSize)
	}
	items := s.ListProblems(actor, f)
	total := len(items)
	start := 0
	if page > 1 {
		if page-1 > total/pageSize {
			start = total
		} else {
			start = (page - 1) * pageSize
		}
	}
	end := min(start+pageSize, total)
	return items[start:end], total, nil
}
