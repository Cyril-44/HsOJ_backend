package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

type typeRow struct {
	Definition TypeDefinition `json:"definition"`
	Ordinal    int            `json:"ordinal"`
}
type contentDocument struct {
	TypeCode      string             `json:"typeCode"`
	TypeConfig    map[string]any     `json:"typeConfig"`
	TimeLimitMS   int                `json:"timeLimitMs"`
	MemoryLimitKB int                `json:"memoryLimitKb"`
	Branches      []LocalizedContent `json:"branches"`
	Metadata      *revisionMetadata  `json:"metadata"`
}

func documentOf(r Revision) contentDocument {
	return contentDocument{r.TypeCode, r.TypeConfig, r.TimeLimitMS, r.MemoryLimitKB, r.Branches, r.metadata}
}
func (d contentDocument) apply(r *Revision) {
	r.TypeCode = d.TypeCode
	r.TypeConfig = d.TypeConfig
	r.TimeLimitMS = d.TimeLimitMS
	r.MemoryLimitKB = d.MemoryLimitKB
	r.Branches = d.Branches
	r.metadata = d.Metadata
}
func nullableID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

const zeroID = "00000000-0000-0000-0000-000000000000"

func (s *Service) UseDatabase(db *sql.DB) error {
	check, err := db.Query(`SELECT current_revision_id,published_revision_id,acl_revision_id,previous_owner_id,new_owner_id FROM problem.problems CROSS JOIN problem.acl_revisions LIMIT 0`)
	if err != nil {
		return err
	}
	check.Close()
	u, err := store.BeginUnit(db, context.Background(), true, uuid.Nil, "initialize_problem_catalog", "initial catalog")
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	banks, err := u.Load("problem.banks", "")
	if err != nil {
		return err
	}
	if len(banks) == 0 {
		rows := []store.Row{}
		for id, b := range s.banks {
			rows = append(rows, store.NewRow("problem.banks", "", id.String(), b))
		}
		for i, code := range s.typeOrder {
			rows = append(rows, store.NewRow("problem.types", "", code, typeRow{s.types[code], i}))
		}
		if err := u.Save(rows); err != nil {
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

func (s *Service) updateBankDatabase(actor, id uuid.UUID, input BankUpdateInput) (Bank, error) {
	u, err := store.BeginUnit(s.db, context.Background(), true, actor, "UpdateBank", input.Reason)
	if err != nil {
		return Bank{}, err
	}
	defer u.Tx.Rollback()
	if actor == uuid.Nil {
		return Bank{}, ErrUnauthorized
	}
	allowed, err := teamModel.HasAdminPermission(context.Background(), u.Tx, actor, "admin.problem_banks.manage")
	if err != nil {
		return Bank{}, err
	}
	if !allowed {
		return Bank{}, ErrUnauthorized
	}
	row, err := u.LoadOne("problem.banks", "", id.String())
	if errors.Is(err, sql.ErrNoRows) {
		return Bank{}, ErrNotFound
	}
	if err != nil {
		return Bank{}, err
	}
	bank, err := store.DecodeRow[Bank](row)
	if err != nil {
		return Bank{}, err
	}
	changed, err := applyBankUpdate(&bank, input)
	if err != nil {
		return Bank{}, err
	}
	if !changed {
		return bank, nil
	}
	row = store.NewRow("problem.banks", "", id.String(), bank)
	if err := u.Save([]store.Row{row}); err != nil {
		return Bank{}, err
	}
	return bank, nil
}

type requestFacts struct {
	actor            uuid.UUID
	admin            bool
	active           bool
	problemManager   bool
	roles            map[uuid.UUID]teamModel.Role
	adminPermissions []string
}

func (f requestFacts) IsActiveUser(id uuid.UUID) bool { return id == f.actor && f.active }
func (f requestFacts) IsAdmin(id uuid.UUID) bool      { return id == f.actor && f.admin }
func (f requestFacts) CanManageSiteResource(id uuid.UUID, permission teamModel.Permission) bool {
	return id == f.actor && permission == teamModel.PermProblemManageAll && f.problemManager
}
func (f requestFacts) TeamIDsForUser(id uuid.UUID) []uuid.UUID {
	out := []uuid.UUID{}
	if id == f.actor {
		for d := range f.roles {
			out = append(out, d)
		}
	}
	return out
}
func (f requestFacts) TeamRolesForUser(id uuid.UUID) map[uuid.UUID]teamModel.Role {
	if id == f.actor {
		return f.roles
	}
	return nil
}
func (f requestFacts) AdminPermissions(ctx context.Context, id uuid.UUID) ([]string, error) {
	if id != f.actor {
		return nil, nil
	}
	return append([]string(nil), f.adminPermissions...), nil
}
func factsIn(tx *sql.Tx, actor uuid.UUID) (requestFacts, error) {
	f := requestFacts{actor: actor, roles: map[uuid.UUID]teamModel.Role{}}
	if actor == uuid.Nil {
		return f, nil
	}
	query := `SELECT EXISTS(SELECT 1 FROM auth.users WHERE id=$1 AND is_active),COALESCE((SELECT role='admin' AND is_active FROM auth.users WHERE id=$1),false),` + teamModel.SiteResourceManagerSQL("$1", teamModel.PermProblemManageAll)
	if err := tx.QueryRow(query, actor).Scan(&f.active, &f.admin, &f.problemManager); err != nil {
		return f, err
	}
	rows, err := tx.Query(`SELECT m.parent_id,m.data#>>'{}' FROM team.members m JOIN team.teams t ON t.id=m.parent_id AND t.deleted_at IS NULL CROSS JOIN auth.users u WHERE m.id=$1 AND m.deleted_at IS NULL AND u.id=$2 AND u.is_active AND NOT EXISTS (SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL)`, actor.String(), actor)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var role teamModel.Role
		if err := rows.Scan(&id, &role); err != nil {
			return f, err
		}
		f.roles[id] = role
	}
	return f, rows.Err()
}

type requestSnapshot struct {
	revisions map[uuid.UUID]bool
	sections  map[uuid.UUID]bool
	testdata  map[uuid.UUID]bool
	acls      map[uuid.UUID]bool
	contents  map[string]uuid.UUID
	before    map[uuid.UUID]Problem
	aclHeads  map[uuid.UUID]uuid.UUID
	banks     map[uuid.UUID]bool
}

func newRequestSnapshot() *requestSnapshot {
	return &requestSnapshot{map[uuid.UUID]bool{}, map[uuid.UUID]bool{}, map[uuid.UUID]bool{}, map[uuid.UUID]bool{}, map[string]uuid.UUID{}, map[uuid.UUID]Problem{}, map[uuid.UUID]uuid.UUID{}, map[uuid.UUID]bool{}}
}

// A request materializes only the selected head and published revision. No
// business state is retained between requests, and historical rows are never
// scanned for a normal read or write.
func (s *Service) runDatabase(scope string, actor uuid.UUID, write bool, action, reason string, run func(*Service) error) error {
	opts := &sql.TxOptions{ReadOnly: !write}
	if !write {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx := s.transaction
	owns := tx == nil
	var unit *store.Unit
	var err error
	if owns {
		if write && (action == "RenameProblem" || action == "DeleteProblem") {
			unit, err = store.BeginUnit(s.db, context.Background(), true, actor, action, reason)
			if err == nil {
				tx = unit.Tx
			}
		} else {
			tx, err = s.db.BeginTx(context.Background(), opts)
		}
		if err != nil {
			return err
		}
		defer tx.Rollback()
	}
	facts, err := factsIn(tx, actor)
	if err != nil {
		return err
	}
	if action == "CreateBank" && !facts.admin {
		allowed, permissionErr := teamModel.HasAdminPermission(context.Background(), tx, actor, "admin.problem_banks.manage")
		if permissionErr != nil {
			return permissionErr
		}
		if allowed {
			facts.adminPermissions = append(facts.adminPermissions, "admin.problem_banks.manage")
		}
	}
	next := NewService(facts)
	next.transaction = tx
	next.testAssetStore = nil
	next.statementPDFValidator = nil
	next.statementAttachmentValidator = s.statementAttachmentValidator
	next.statementAttachmentBinder = s.statementAttachmentBinder
	next.forkAttachmentBinder = s.forkAttachmentBinder
	next.banks = map[uuid.UUID]Bank{}
	next.banksBySlug = map[string]uuid.UUID{}
	next.types = map[string]TypeDefinition{}
	next.typeOrder = nil
	for _, table := range []string{"problem.banks", "problem.types"} {
		rows, err := tx.Query(`SELECT data FROM ` + table + ` WHERE deleted_at IS NULL ORDER BY id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return err
			}
			if table == "problem.banks" {
				var b Bank
				if err := json.Unmarshal(raw, &b); err != nil {
					rows.Close()
					return err
				}
				next.banks[b.ID] = b
				next.banksBySlug[b.Slug] = b.ID
			} else {
				var v typeRow
				if err := json.Unmarshal(raw, &v); err != nil {
					rows.Close()
					return err
				}
				next.types[v.Definition.Code] = v.Definition
				next.typeOrder = append(next.typeOrder, v.Definition.Code)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	next.tagLookup = func(name string) (Tag, bool, error) {
		var raw []byte
		err := tx.QueryRow(`SELECT data FROM problem.tags WHERE parent_id='' AND id=$1 AND deleted_at IS NULL`, strings.ToLower(name)).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return Tag{}, false, nil
		}
		if err != nil {
			return Tag{}, false, err
		}
		var t Tag
		err = json.Unmarshal(raw, &t)
		return t, true, err
	}
	snapshot := newRequestSnapshot()
	for id := range next.banks {
		snapshot.banks[id] = true
	}
	condition, args := "false", []any{}
	if scope != "" {
		condition = "slug=$1"
		args = append(args, strings.ToLower(strings.TrimSpace(scope)))
	} else if action == "IntegrityIssues" || action == "AdminProblemTrash" {
		condition = "true"
	}
	query := `SELECT id,slug,owner_id,bank_id,COALESCE(current_revision_id,'` + zeroID + `'),COALESCE(published_revision_id,'` + zeroID + `'),COALESCE(acl_revision_id,'` + zeroID + `'),created_at,updated_at,deleted_at FROM problem.problems WHERE ` + condition
	if write {
		query += " FOR UPDATE"
	}
	rows, err := tx.Query(query, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		p := &storedProblem{}
		if err := rows.Scan(&p.ID, &p.Slug, &p.OwnerID, &p.BankID, &p.CurrentRevisionID, &p.PublishedRevisionID, &p.aclRevisionID, &p.CreatedAt, &p.UpdatedAt, &p.DeletedAt); err != nil {
			rows.Close()
			return err
		}
		next.problems[p.ID] = p
		next.problemsBySlug[p.Slug] = p.ID
		snapshot.before[p.ID] = p.Problem
		snapshot.aclHeads[p.ID] = p.aclRevisionID
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	loadData := action == "PatchEditor" || action == "PublishEditor" || action == "RestoreEditor" || action == "PublishedInputs" || strings.Contains(action, "Testdata") || strings.Contains(action, "TestData") || action == "FileReferences"
	for _, p := range next.problems {
		revs, err := tx.Query(revisionSelect+` WHERE r.problem_id=$1 AND r.id IN ($2,$3) ORDER BY r.revision_no`, p.ID, nullableID(p.CurrentRevisionID), nullableID(p.PublishedRevisionID))
		if err != nil {
			return err
		}
		for revs.Next() {
			r, cid, err := scanRevision(revs)
			if err != nil {
				revs.Close()
				return err
			}
			p.revisions = append(p.revisions, r)
			snapshot.revisions[r.ID] = true
			if r.TestdataID != uuid.Nil {
				snapshot.testdata[r.TestdataID] = true
			}
			raw, _ := json.Marshal(documentOf(r))
			snapshot.contents[p.ID.String()+"\x00"+string(raw)] = cid
		}
		err = revs.Err()
		revs.Close()
		if err != nil {
			return err
		}
		if current, ok := p.currentRevision(); ok && current.metadata != nil {
			p.meta = current.metadata.Meta
			p.Languages = current.metadata.Languages
		}
		// Normal reads and writes need only the current independent heads. The
		// section history endpoints read older rows on demand; restores fetch
		// their selected target separately inside the same transaction.
		sectionRows, err := tx.Query(`SELECT DISTINCT ON(section) id,section,revision_no,COALESCE(source_revision_id,'`+zeroID+`'),COALESCE(created_by,'`+zeroID+`'),reason,created_at,data FROM problem.section_revisions WHERE problem_id=$1 ORDER BY section,revision_no DESC`, p.ID)
		if err != nil {
			return err
		}
		for sectionRows.Next() {
			var h SectionRevision
			if err := sectionRows.Scan(&h.ID, &h.Section, &h.Version, &h.SourceRevisionID, &h.CreatedBy, &h.Reason, &h.CreatedAt, &h.Data); err != nil {
				sectionRows.Close()
				return err
			}
			p.sectionHistory = append(p.sectionHistory, h)
			snapshot.sections[h.ID] = true
		}
		err = sectionRows.Err()
		sectionRows.Close()
		if err != nil {
			return err
		}
		if p.aclRevisionID != uuid.Nil {
			acl, err := readACL(tx, p.ID, p.aclRevisionID)
			if err != nil {
				return err
			}
			p.aclHistory = []ACLRevision{acl}
			p.testdataDownloadsEnabled = acl.TestdataDownloadsEnabled
			p.grants = cloneGrants(acl.Items)
			snapshot.acls[acl.ID] = true
		}
		if loadData {
			for _, r := range p.revisions {
				if r.TestdataID == uuid.Nil {
					continue
				}
				var draft []byte
				var judged []byte
				if err := tx.QueryRow(`SELECT draft,judge_data FROM problem.testdata WHERE id=$1 AND problem_id=$2`, r.TestdataID, p.ID).Scan(&draft, &judged); err != nil {
					return err
				}
				if r.ID == p.CurrentRevisionID {
					var d storedDraft
					if err := json.Unmarshal(draft, &d); err != nil {
						return err
					}
					p.draftHistory = []storedDraft{d}
					next.draftComponents[r.TestdataID] = d
				}
				if len(judged) > 0 {
					var data TestDataRevision
					if err := json.Unmarshal(judged, &data); err != nil {
						return err
					}
					next.testdata[data.ID] = data
					next.problemTestData[p.ID] = append(next.problemTestData[p.ID], data.ID)
				}
			}
		}
	}
	if err := run(next); err != nil {
		return err
	}
	if !write {
		return nil
	}
	if err := saveRequest(tx, next, snapshot, actor, action, reason); err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) {
			if pg.Code == "23505" && (pg.ConstraintName == "problems_slug_key" || pg.ConstraintName == "problem_bank_slug") {
				return ErrSlugExists
			}
			if pg.Code == "23503" || pg.Code == "23514" {
				return ErrInvalidInput
			}
		}
		return err
	}
	if owns {
		return tx.Commit()
	}
	return nil
}

const revisionSelect = `SELECT r.id,r.problem_id,r.revision_no,r.state,COALESCE(r.created_by,'` + zeroID + `'),r.reason,r.created_at,r.published_at,COALESCE(r.testdata_id,'` + zeroID + `'),COALESCE(r.file_manifest_id,'` + zeroID + `'),r.action,r.operation_id,r.content_id,c.data FROM problem.revisions r JOIN problem.content_versions c ON c.id=r.content_id`

func scanRevision(row interface{ Scan(...any) error }) (Revision, uuid.UUID, error) {
	var r Revision
	var cid uuid.UUID
	var raw []byte
	err := row.Scan(&r.ID, &r.ProblemID, &r.RevisionNo, &r.State, &r.CreatedBy, &r.Reason, &r.CreatedAt, &r.PublishedAt, &r.TestdataID, &r.FileManifestID, &r.Action, &r.OperationID, &cid, &raw)
	if err != nil {
		return r, cid, err
	}
	var doc contentDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return r, cid, err
	}
	doc.apply(&r)
	return r, cid, nil
}

const aclColumns = `a.id,a.revision_no,COALESCE(a.created_by,'` + zeroID + `'),a.reason,a.created_at,a.testdata_downloads_enabled,a.previous_owner_id,a.new_owner_id`

func (a *ACLRevision) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&a.ID, &a.RevisionNo, &a.ChangedBy, &a.Reason, &a.CreatedAt, &a.TestdataDownloadsEnabled, &a.PreviousOwnerID, &a.NewOwnerID)
}

func readACL(tx *sql.Tx, problemID, id uuid.UUID) (ACLRevision, error) {
	var a ACLRevision
	a.Items = []Grant{}
	if err := a.scan(tx.QueryRow(`SELECT `+aclColumns+` FROM problem.acl_revisions a WHERE problem_id=$1 AND id=$2`, problemID, id)); err != nil {
		return a, err
	}
	rows, err := tx.Query(`SELECT id,CASE WHEN sitewide THEN 'sitewide' WHEN team_id IS NOT NULL THEN 'team' ELSE 'user' END,COALESCE(user_id::text,team_id),to_json(team_roles),permission,effect,expires_at,COALESCE(created_by,'`+zeroID+`'),created_at FROM problem.acl_entries WHERE revision_id=$1 ORDER BY created_at,id`, id)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	for rows.Next() {
		g := Grant{ProblemID: problemID}
		var roles []byte
		var subjectID sql.NullString
		if err := rows.Scan(&g.ID, &g.Subject, &subjectID, &roles, &g.Permission, &g.Effect, &g.ExpiresAt, &g.CreatedBy, &g.CreatedAt); err != nil {
			return a, err
		}
		g.SubjectID = uuid.Nil
		if subjectID.Valid {
			parsed, err := uuid.Parse(subjectID.String)
			if err != nil {
				return a, err
			}
			g.SubjectID = parsed
		}
		if err := json.Unmarshal(roles, &g.TeamRoles); err != nil {
			return a, err
		}
		a.Items = append(a.Items, g)
	}
	return a, rows.Err()
}

func saveRequest(tx *sql.Tx, next *Service, before *requestSnapshot, actor uuid.UUID, action, reason string) error {
	for id, b := range next.banks {
		if before.banks[id] {
			continue
		}
		raw, _ := json.Marshal(b)
		if _, err := tx.Exec(`INSERT INTO problem.banks(parent_id,id,data) VALUES('',$1,$2)`, id.String(), raw); err != nil {
			return err
		}
	}
	for key, t := range next.tagsByKey {
		raw, _ := json.Marshal(t)
		result, err := tx.Exec(`INSERT INTO problem.tags(parent_id,id,data) VALUES('',$1,$2) ON CONFLICT(parent_id,id) DO NOTHING`, key, raw)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
		}
	}
	for _, p := range next.problems {
		_, exists := before.before[p.ID]
		if !exists {
			if _, err := tx.Exec(`INSERT INTO problem.problems(id,slug,owner_id,bank_id,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6)`, p.ID, p.Slug, p.OwnerID, p.BankID.String(), p.CreatedAt, p.UpdatedAt); err != nil {
				return err
			}
			if ids, err := statementAttachmentIDs(p.Current().Branches); err != nil {
				return err
			} else if p.forkedFromSlug != "" && next.forkAttachmentBinder != nil {
				if err := next.forkAttachmentBinder(tx, p.OwnerID, p.ID, p.Slug, p.forkedFromSlug, ids); err != nil {
					return err
				}
			} else if next.statementAttachmentBinder != nil {
				if err := next.statementAttachmentBinder(tx, p.OwnerID, p.ID, p.Slug, ids); err != nil {
					return err
				}
			}
		}
		for _, r := range p.revisions {
			if before.revisions[r.ID] {
				continue
			}
			if r.TestdataID != uuid.Nil && !before.testdata[r.TestdataID] {
				var exists bool
				if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM problem.testdata WHERE id=$1 AND problem_id=$2)`, r.TestdataID, p.ID).Scan(&exists); err != nil {
					return err
				}
				if !exists {
					var draft storedDraft
					if len(p.draftHistory) > 0 {
						draft = p.draftHistory[len(p.draftHistory)-1]
					}
					raw, _ := json.Marshal(draft)
					var judged any
					if j, ok := next.testdata[r.TestdataID]; ok {
						b, _ := json.Marshal(j)
						judged = b
					}
					if _, err := tx.Exec(`INSERT INTO problem.testdata(id,problem_id,draft,judge_data) VALUES($1,$2,$3,$4)`, r.TestdataID, p.ID, raw, judged); err != nil {
						return err
					}
				}
				before.testdata[r.TestdataID] = true
			}
			raw, err := json.Marshal(documentOf(r))
			if err != nil {
				return err
			}
			cid, ok := before.contents[p.ID.String()+"\x00"+string(raw)]
			if !ok {
				cid = uuid.New()
				if _, err := tx.Exec(`INSERT INTO problem.content_versions(id,problem_id,data,summary) VALUES($1,$2,$3,$4)`, cid, p.ID, raw, summaryJSON(r)); err != nil {
					return err
				}
				before.contents[p.ID.String()+"\x00"+string(raw)] = cid
			}
			op := r.OperationID
			if op == uuid.Nil {
				op = uuid.New()
			}
			kind := r.Action
			if kind == "" {
				kind = action
			}
			if _, err := tx.Exec(`INSERT INTO problem.revisions(id,problem_id,revision_no,content_id,testdata_id,file_manifest_id,action,operation_id,state,created_by,reason,created_at,published_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, r.ID, p.ID, r.RevisionNo, cid, nullableID(r.TestdataID), nullableID(r.FileManifestID), kind, op, r.State, nullableID(r.CreatedBy), r.Reason, r.CreatedAt, r.PublishedAt); err != nil {
				return err
			}
		}
		for _, h := range p.sectionHistory {
			if before.sections[h.ID] {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO problem.section_revisions(id,problem_id,section,revision_no,source_revision_id,created_by,reason,created_at,data) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, h.ID, p.ID, h.Section, h.Version, nullableID(h.SourceRevisionID), nullableID(h.CreatedBy), h.Reason, h.CreatedAt, h.Data); err != nil {
				return err
			}
		}
		for _, a := range p.aclHistory {
			if before.acls[a.ID] {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO problem.acl_revisions(id,problem_id,revision_no,created_by,reason,created_at,testdata_downloads_enabled,previous_owner_id,new_owner_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.ID, p.ID, a.RevisionNo, nullableID(a.ChangedBy), a.Reason, a.CreatedAt, a.TestdataDownloadsEnabled, a.PreviousOwnerID, a.NewOwnerID); err != nil {
				return err
			}
			for _, g := range a.Items {
				var user, team any
				if g.Subject == SubjectUser {
					user = g.SubjectID
				}
				if g.Subject == SubjectTeam {
					team = g.SubjectID
				}
				sitewide := g.Subject == SubjectSitewide
				roles := []string{}
				for _, r := range g.TeamRoles {
					roles = append(roles, string(r))
				}
				if _, err := tx.Exec(`INSERT INTO problem.acl_entries(revision_id,id,user_id,team_id,sitewide,team_roles,permission,effect,expires_at,created_by,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, a.ID, g.ID, user, team, sitewide, roles, g.Permission, g.Effect, g.ExpiresAt, nullableID(g.CreatedBy), g.CreatedAt); err != nil {
					return err
				}
			}
			p.aclRevisionID = a.ID
		}
		if _, err := tx.Exec(`UPDATE problem.problems SET slug=$2,current_revision_id=$3,published_revision_id=$4,acl_revision_id=$5,updated_at=$6,deleted_at=$7,owner_id=$8 WHERE id=$1`, p.ID, p.Slug, nullableID(p.CurrentRevisionID), nullableID(p.PublishedRevisionID), nullableID(p.aclRevisionID), p.UpdatedAt, p.DeletedAt, p.OwnerID); err != nil {
			return err
		}
	}
	return nil
}

func summaryJSON(r Revision) []byte { b, _ := json.Marshal(summaryDocument(documentOf(r))); return b }
