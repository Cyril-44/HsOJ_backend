// One-time offline conversion of importer-generated private raw links to canonical statement assets.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
)

var legacyAsset = regexp.MustCompile(`\]\(/files/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})/raw\)`)

type reference struct {
	id uuid.UUID
}
type head struct {
	id, content uuid.UUID
	state       string
	testdata    uuid.NullUUID
	manifest    uuid.NullUUID
	publishedAt sql.NullTime
	contentData []byte
	summary     []byte
	rewritten   []byte
	references  []reference
}
type problem struct {
	id, owner uuid.UUID
	current   uuid.UUID
	published uuid.NullUUID
	heads     map[uuid.UUID]*head
	headOrder []uuid.UUID
	refs      map[uuid.UUID]bool
}
type counts struct{ problems, heads, refs int }

func rewrite(data []byte) ([]byte, []reference, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil, err
	}
	refs := []reference{}
	var rewriteString = func(raw json.RawMessage) (json.RawMessage, error) {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return raw, nil
		}
		out := legacyAsset.ReplaceAllStringFunc(value, func(s string) string {
			m := legacyAsset.FindStringSubmatch(s)
			id, err := uuid.Parse(m[1])
			if err != nil {
				return s
			}
			refs = append(refs, reference{id: id})
			return "](/assets/" + id.String() + ")"
		})
		return json.Marshal(out)
	}
	rewriteField := func(object map[string]json.RawMessage, key string) error {
		if raw, ok := object[key]; ok {
			updated, err := rewriteString(raw)
			if err != nil {
				return err
			}
			object[key] = updated
		}
		return nil
	}
	rawBranches, ok := doc["branches"]
	if !ok {
		return data, refs, nil
	}
	var branches []map[string]json.RawMessage
	if err := json.Unmarshal(rawBranches, &branches); err != nil {
		return nil, nil, err
	}
	for _, branch := range branches {
		mode := string(branch["statementMode"])
		if mode != `"custom"` {
			for _, key := range []string{"statement", "inputSpec", "outputSpec", "constraints"} {
				if err := rewriteField(branch, key); err != nil {
					return nil, nil, err
				}
			}
		}
		var sections []map[string]json.RawMessage
		if raw := branch["sections"]; len(raw) != 0 && mode == `"custom"` {
			if err := json.Unmarshal(raw, &sections); err != nil {
				return nil, nil, err
			}
			for _, section := range sections {
				if string(section["type"]) == `"markdown"` {
					if err := rewriteField(section, "markdown"); err != nil {
						return nil, nil, err
					}
				}
				if err := rewriteSampleExplanation(section, rewriteField); err != nil {
					return nil, nil, err
				}
			}
			updated, err := json.Marshal(sections)
			if err != nil {
				return nil, nil, err
			}
			branch["sections"] = updated
		}
		var samples []map[string]json.RawMessage
		if raw := branch["samples"]; len(raw) != 0 && mode != `"custom"` {
			if err := json.Unmarshal(raw, &samples); err != nil {
				return nil, nil, err
			}
			for _, sample := range samples {
				if err := rewriteField(sample, "explanation"); err != nil {
					return nil, nil, err
				}
			}
			updated, err := json.Marshal(samples)
			if err != nil {
				return nil, nil, err
			}
			branch["samples"] = updated
		}
	}
	if len(refs) == 0 {
		return data, refs, nil
	}
	doc["branches"], _ = json.Marshal(branches)
	out, err := json.Marshal(doc)
	return out, refs, err
}

func rewriteSampleExplanation(object map[string]json.RawMessage, rewriteField func(map[string]json.RawMessage, string) error) error {
	raw := object["sample"]
	if len(raw) == 0 {
		return nil
	}
	var sample map[string]json.RawMessage
	if err := json.Unmarshal(raw, &sample); err != nil {
		return err
	}
	if err := rewriteField(sample, "explanation"); err != nil {
		return err
	}
	updated, err := json.Marshal(sample)
	if err == nil {
		object["sample"] = updated
	}
	return err
}

func run(ctx context.Context, db *sql.DB, apply bool) (counts, error) {
	var result counts
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: !apply})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT p.id,p.owner_id,p.current_revision_id,p.published_revision_id
FROM problem.problems p
WHERE p.deleted_at IS NULL AND (
 EXISTS (SELECT 1 FROM problem.revisions r JOIN problem.content_versions c ON c.id=r.content_id
   WHERE r.problem_id=p.id AND r.id=p.current_revision_id AND (c.data->'branches')::text LIKE '%](/files/%/raw)%')
 OR EXISTS (SELECT 1 FROM problem.revisions r JOIN problem.content_versions c ON c.id=r.content_id
   WHERE r.problem_id=p.id AND r.id=p.published_revision_id AND (c.data->'branches')::text LIKE '%](/files/%/raw)%')
) ORDER BY p.id`)
	if err != nil {
		return result, err
	}
	ps := []*problem{}
	for rows.Next() {
		p := &problem{heads: map[uuid.UUID]*head{}, refs: map[uuid.UUID]bool{}}
		if err = rows.Scan(&p.id, &p.owner, &p.current, &p.published); err != nil {
			rows.Close()
			return result, err
		}
		ps = append(ps, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	for _, p := range ps {
		if apply {
			if _, err = tx.ExecContext(ctx, `SELECT id FROM problem.problems WHERE id=$1 FOR UPDATE`, p.id); err != nil {
				return result, err
			}
		}
		ids := make([]uuid.UUID, 0, 2)
		if p.published.Valid {
			ids = append(ids, p.published.UUID)
		}
		if p.current != uuid.Nil && (!p.published.Valid || p.current != p.published.UUID) {
			ids = append(ids, p.current)
		}
		for _, id := range ids {
			h := &head{id: id}
			err = tx.QueryRowContext(ctx, `SELECT r.content_id,r.state,r.testdata_id,r.file_manifest_id,r.published_at,c.data,c.summary FROM problem.revisions r JOIN problem.content_versions c ON c.id=r.content_id WHERE r.problem_id=$1 AND r.id=$2`, p.id, id).Scan(&h.content, &h.state, &h.testdata, &h.manifest, &h.publishedAt, &h.contentData, &h.summary)
			if err != nil {
				return result, err
			}
			h.rewritten, h.references, err = rewrite(h.contentData)
			if err != nil {
				return result, err
			}
			p.heads[id] = h
			p.headOrder = append(p.headOrder, id)
			for _, ref := range h.references {
				p.refs[ref.id] = true
			}
		}
		if len(p.refs) == 0 {
			continue
		}
		result.problems++
		result.refs += len(p.refs)
		for _, id := range ids {
			if len(p.heads[id].references) != 0 {
				result.heads++
			}
		}
		for fileID := range p.refs {
			var category, owner string
			var deleted sql.NullTime
			fileQuery := `SELECT category,COALESCE(owner_id::text,''),deleted_at FROM storage.files WHERE id=$1`
			if apply {
				fileQuery += ` FOR SHARE`
			}
			e := tx.QueryRowContext(ctx, fileQuery, fileID).Scan(&category, &owner, &deleted)
			if e != nil {
				return result, fmt.Errorf("problem %s has unavailable referenced asset", p.id)
			}
			if category != "assets" || deleted.Valid {
				return result, fmt.Errorf("problem %s has inactive or non-asset file metadata", p.id)
			}
			var bound bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage.problem_statement_attachments WHERE problem_id=$1 AND file_id=$2)`, p.id, fileID).Scan(&bound); e != nil {
				return result, e
			}
			if owner != p.owner.String() && !bound {
				return result, fmt.Errorf("problem %s references an asset neither owned nor bound to it", p.id)
			}
			if apply && !bound {
				if _, e = tx.ExecContext(ctx, `INSERT INTO storage.problem_statement_attachments(problem_id,file_id,created_by) VALUES($1,$2,$3)`, p.id, fileID, p.owner); e != nil {
					return result, e
				}
			}
		}
		if apply {
			if err = applyProblem(ctx, tx, p); err != nil {
				return result, err
			}
		}
	}
	if apply {
		if err = tx.Commit(); err != nil {
			return result, err
		}
	}
	fmt.Printf("Problems with affected heads: %d; changed heads: %d; distinct assets: %d; applied: %t\n", result.problems, result.heads, result.refs, apply)
	return result, nil
}

func applyProblem(ctx context.Context, tx *sql.Tx, p *problem) error {
	newIDs := map[uuid.UUID]uuid.UUID{}
	operation := uuid.New()
	for _, old := range p.headOrder {
		h := p.heads[old]
		if len(h.references) == 0 {
			continue
		}
		contentID, revisionID := uuid.New(), uuid.New()
		newIDs[old] = revisionID
		if _, err := tx.ExecContext(ctx, `INSERT INTO problem.content_versions(id,problem_id,data,summary) VALUES($1,$2,$3,$4)`, contentID, p.id, h.rewritten, h.summary); err != nil {
			return err
		}
		var next int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0)+1 FROM problem.revisions WHERE problem_id=$1`, p.id).Scan(&next); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO problem.revisions(id,problem_id,revision_no,content_id,testdata_id,file_manifest_id,action,operation_id,state,created_by,reason,created_at,published_at) VALUES($1,$2,$3,$4,$5,$6,'repair_statement_assets',$7,$8,NULL,$9,now(),$10)`, revisionID, p.id, next, contentID, h.testdata, h.manifest, operation, h.state, "convert statement asset references", h.publishedAt); err != nil {
			return err
		}
	}
	if id, ok := newIDs[p.current]; ok {
		if _, err := tx.ExecContext(ctx, `UPDATE problem.problems SET current_revision_id=$2,updated_at=now() WHERE id=$1`, p.id, id); err != nil {
			return err
		}
		var branchData map[string]json.RawMessage
		branchDataRaw := p.heads[p.current].rewritten
		if err := json.Unmarshal(branchDataRaw, &branchData); err != nil {
			return err
		}
		statement := map[string]json.RawMessage{"branches": branchData["branches"]}
		b, err := json.Marshal(statement)
		if err != nil {
			return err
		}
		var version int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0)+1 FROM problem.section_revisions WHERE problem_id=$1 AND section='statement'`, p.id).Scan(&version); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO problem.section_revisions(id,problem_id,section,revision_no,source_revision_id,created_by,reason,created_at,data) VALUES($1,$2,'statement',$3,$4,NULL,$5,now(),$6)`, uuid.New(), p.id, version, id, "convert statement asset references", b); err != nil {
			return err
		}
	}
	if p.published.Valid {
		if id, ok := newIDs[p.published.UUID]; ok {
			if _, err := tx.ExecContext(ctx, `UPDATE problem.problems SET published_revision_id=$2 WHERE id=$1`, p.id, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func main() {
	apply := flag.Bool("apply", false, "append repaired immutable revisions (default: read-only preflight)")
	flag.Parse()
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "set DATABASE_URL in the environment")
		os.Exit(2)
	}
	db, err := sql.Open("pgx", dsn)
	if err == nil {
		defer db.Close()
		_, err = run(context.Background(), db, *apply)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = errors.New("repair preflight found a missing row")
		}
		fmt.Fprintln(os.Stderr, "repair stopped:", err)
		os.Exit(1)
	}
}
