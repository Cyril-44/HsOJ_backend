package problem

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/store"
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

// These values live only for one directory read. Permission checks must not
// repeat account/team queries for every problem, nor persist across requests.
type directoryIdentity struct {
	admin bool
	teams []uuid.UUID
}

func (i directoryIdentity) IsAdmin(uuid.UUID) bool               { return i.admin }
func (i directoryIdentity) TeamIDsForUser(uuid.UUID) []uuid.UUID { return i.teams }

type directoryDomains struct {
	DomainPermissions
	view map[uuid.UUID]bool
}

func (d directoryDomains) Authorized(actor, id uuid.UUID, permission domain.Permission) bool {
	if permission != domain.PermProblemView {
		return d.DomainPermissions.Authorized(actor, id, permission)
	}
	if allowed, ok := d.view[id]; ok {
		return allowed
	}
	allowed := d.DomainPermissions.Authorized(actor, id, permission)
	d.view[id] = allowed
	return allowed
}

// Directory reads need the current and last published revision's titles and
// permissions. They never load statement bodies, drafts, testdata or histories.
// Reuse the existing visibility/filter rules on this request's row projection.
func (s *Service) databaseProblemDirectory(actor uuid.UUID, filters ...ListFilter) ([]ProblemSummary, error) {
	identity := directoryIdentity{}
	if s.identities != nil && actor != uuid.Nil {
		identity.admin = s.identities.IsAdmin(actor)
		if !identity.admin {
			identity.teams = s.identities.TeamIDsForUser(actor)
		}
	}
	u, err := store.BeginUnit(s.db, context.Background(), false, actor, "ListProblems", "")
	if err != nil {
		return nil, err
	}
	defer u.Tx.Rollback()
	next := NewService(identity)
	next.banks = map[uuid.UUID]Bank{}
	if s.domains != nil {
		next.domains = directoryDomains{s.domains, map[uuid.UUID]bool{}}
	}
	bankRows, err := u.Load("problem.banks", "")
	if err != nil {
		return nil, err
	}
	for _, row := range bankRows {
		bank, err := store.DecodeRow[Bank](row)
		if err != nil {
			return nil, err
		}
		next.banks[bank.ID] = bank
	}
	tagRows, err := u.Load("problem.tags", "")
	if err != nil {
		return nil, err
	}
	for _, row := range tagRows {
		tag, err := store.DecodeRow[Tag](row)
		if err != nil {
			return nil, err
		}
		next.tagsByKey[row.ID] = tag
	}
	rows, err := u.Tx.Query(`
		WITH published AS (
			SELECT DISTINCT ON (parent_id) parent_id, id
			FROM problem.revisions
			WHERE deleted_at IS NULL AND data->>'state' = 'active'
			  AND data->>'publishedAt' IS NOT NULL
			ORDER BY parent_id, (data->>'revisionNo')::int DESC
		)
		SELECT p.data,
		       r.data - 'branches' || jsonb_build_object('branches',
		           COALESCE((SELECT jsonb_agg(jsonb_build_object(
		               'branch', b->>'branch', 'language', b->>'language', 'title', b->>'title'))
		               FROM jsonb_array_elements(r.data->'branches') b), '[]'::jsonb))
		FROM problem.problems p
		LEFT JOIN published ON published.parent_id = p.id
		JOIN problem.revisions r ON r.parent_id = p.id AND r.deleted_at IS NULL
		  AND (r.id = p.data->'problem'->>'currentRevisionId' OR r.id = published.id)
		WHERE p.deleted_at IS NULL AND p.data->'problem'->>'deletedAt' IS NULL`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var rawProblem, rawRevision []byte
		if err := rows.Scan(&rawProblem, &rawRevision); err != nil {
			rows.Close()
			return nil, err
		}
		var value problemRow
		var revision revisionRow
		if err := json.Unmarshal(rawProblem, &value); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal(rawRevision, &revision); err != nil {
			rows.Close()
			return nil, err
		}
		p := next.problems[value.Problem.ID]
		if p == nil {
			p = &storedProblem{Problem: value.Problem, meta: value.Meta, publishedBaseline: value.PublishedBaseline}
			next.problems[p.ID] = p
		}
		revision.Revision.metadata = revision.Metadata
		p.revisions = append(p.revisions, revision.Revision)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	grants, err := u.Tx.Query(`SELECT parent_id, data FROM problem.grants WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer grants.Close()
	for grants.Next() {
		var parent uuid.UUID
		var raw []byte
		var grant Grant
		if err := grants.Scan(&parent, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &grant); err != nil {
			return nil, err
		}
		if p := next.problems[parent]; p != nil {
			p.grants = append(p.grants, grant)
		}
	}
	if err := grants.Err(); err != nil {
		return nil, err
	}
	grants.Close()
	// Release the row snapshot before consulting domain permissions, which may
	// use this same connection pool (including single-connection deployments).
	if err := u.Tx.Commit(); err != nil {
		return nil, err
	}
	return next.ListProblems(actor, filters...), nil
}
