package problem

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

type problemRow struct {
	Problem           Problem            `json:"problem"`
	Meta              problemMeta        `json:"meta"`
	PublishedBaseline *publishedBaseline `json:"publishedBaseline,omitempty"`
}
type revisionRow struct {
	Revision
	Metadata *revisionMetadata `json:"metadata,omitempty"`
}
type typeRow struct {
	Definition TypeDefinition `json:"definition"`
	Ordinal    int            `json:"ordinal"`
}

func (s *Service) UseDatabase(db *sql.DB) error {
	u, err := store.BeginUnit(db, context.Background(), true, uuid.Nil, "initialize_problem_catalog", "initial catalog")
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	rows, err := u.Load("problem.banks", "")
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		catalog := []store.Row{}
		for id, value := range s.banks {
			catalog = append(catalog, store.NewRow("problem.banks", "", id.String(), value))
		}
		for i, code := range s.typeOrder {
			catalog = append(catalog, store.NewRow("problem.types", "", code, typeRow{s.types[code], i}))
		}
		if err := u.Save(catalog); err != nil {
			return err
		}
	}
	s.db = db
	s.banks = nil
	s.banksBySlug = nil
	s.types = nil
	s.typeOrder = nil
	s.problems = nil
	s.problemsBySlug = nil
	s.testdata = nil
	s.problemTestData = nil
	s.tagsByKey = nil

	return nil
}

func (s *Service) runDatabase(scope string, actor uuid.UUID, write bool, action, reason string, run func(*Service) error) error {
	u, err := store.BeginUnit(s.db, context.Background(), write, actor, action, reason)
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	next := NewService(s.identities)
	next.domains = s.domains
	next.testAssetStore = s.testAssetStore
	next.statementPDFValidator = s.statementPDFValidator
	next.banks = map[uuid.UUID]Bank{}
	next.banksBySlug = map[string]uuid.UUID{}
	next.types = map[string]TypeDefinition{}
	next.typeOrder = nil
	load := func(table, scope string, decode func(store.Row) error) error {
		rows, err := u.Load(table, scope)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := decode(r); err != nil {
				return fmt.Errorf("decode %s: %w", table, err)
			}
		}
		return nil
	}
	if err := load("problem.banks", "", func(row store.Row) error {
		value, err := store.DecodeRow[Bank](row)
		if err != nil {
			return err
		}
		next.banks[value.ID] = value
		next.banksBySlug[value.Slug] = value.ID
		return nil
	}); err != nil {
		return err
	}
	types := []typeRow{}
	if err := load("problem.types", "", func(row store.Row) error {
		value, err := store.DecodeRow[typeRow](row)
		if err != nil {
			return err
		}
		types = append(types, value)
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(types, func(i, j int) bool { return types[i].Ordinal < types[j].Ordinal })
	for _, value := range types {
		next.types[value.Definition.Code] = value.Definition
		next.typeOrder = append(next.typeOrder, value.Definition.Code)
	}
	if err := load("problem.tags", "", func(row store.Row) error {
		value, err := store.DecodeRow[Tag](row)
		if err != nil {
			return err
		}
		next.tagsByKey[row.ID] = value
		return nil
	}); err != nil {
		return err
	}
	idScope := scope
	if scope != "" {
		var id string
		err := u.Tx.QueryRowContext(context.Background(), `SELECT id FROM problem.problems WHERE data->'problem'->>'slug'=$1 AND deleted_at IS NULL`, scope).Scan(&id)
		if err == sql.ErrNoRows {
			id = "__missing__"
		} else if err != nil {
			return err
		}
		idScope = id
	}
	if err := load("problem.problems", idScope, func(row store.Row) error {
		value, err := store.DecodeRow[problemRow](row)
		if err != nil {
			return err
		}
		p := &storedProblem{Problem: value.Problem, meta: value.Meta, publishedBaseline: value.PublishedBaseline}
		next.problems[p.ID] = p
		next.problemsBySlug[p.Slug] = p.ID
		return nil
	}); err != nil {
		return err
	}
	for _, table := range []string{"problem.revisions", "problem.grants", "problem.drafts", "problem.testdata"} {
		if err := load(table, idScope, func(row store.Row) error {
			parent, err := uuid.Parse(row.Parent)
			if err != nil {
				return err
			}
			p := next.problems[parent]
			if p == nil {
				u.Ignore(row)
				return nil
			}
			switch table {
			case "problem.revisions":
				value, err := store.DecodeRow[revisionRow](row)
				if err != nil {
					return err
				}
				value.Revision.metadata = value.Metadata
				p.revisions = append(p.revisions, value.Revision)
			case "problem.grants":
				value, err := store.DecodeRow[Grant](row)
				if err != nil {
					return err
				}
				p.grants = append(p.grants, value)
			case "problem.drafts":
				value, err := store.DecodeRow[storedDraft](row)
				if err != nil {
					return err
				}
				p.draftHistory = append(p.draftHistory, value)
			case "problem.testdata":
				value, err := store.DecodeRow[TestDataRevision](row)
				if err != nil {
					return err
				}
				next.testdata[value.ID] = value
				next.problemTestData[parent] = append(next.problemTestData[parent], value.ID)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, p := range next.problems {
		sort.Slice(p.revisions, func(i, j int) bool { return p.revisions[i].RevisionNo < p.revisions[j].RevisionNo })
		sort.Slice(p.draftHistory, func(i, j int) bool { return p.draftHistory[i].UpdatedAt.Before(p.draftHistory[j].UpdatedAt) })
	}
	if err := run(next); err != nil {
		return err
	}
	if !write {
		return nil
	}
	return u.Save(next.databaseRows())
}

func (s *Service) databaseRows() []store.Row {
	rows := []store.Row{}
	add := func(table, parent, id string, value any) { rows = append(rows, store.NewRow(table, parent, id, value)) }
	for id, value := range s.banks {
		add("problem.banks", "", id.String(), value)
	}
	for i, code := range s.typeOrder {
		add("problem.types", "", code, typeRow{s.types[code], i})
	}
	for key, value := range s.tagsByKey {
		add("problem.tags", "", key, value)
	}
	for id, p := range s.problems {
		add("problem.problems", "", id.String(), problemRow{Problem: p.Problem, Meta: p.meta, PublishedBaseline: p.publishedBaseline})
		for _, value := range p.revisions {
			add("problem.revisions", id.String(), value.ID.String(), revisionRow{Revision: value, Metadata: value.metadata})
		}
		for _, value := range p.grants {
			add("problem.grants", id.String(), value.ID.String(), value)
		}
		for i, value := range p.draftHistory {
			add("problem.drafts", id.String(), strconv.Itoa(i+1), value)
		}
	}
	for id, value := range s.testdata {
		add("problem.testdata", value.ProblemID.String(), id.String(), value)
	}
	return rows
}
