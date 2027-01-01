package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

func cloneRevisionHistory(in []Revision) []Revision {
	out := make([]Revision, len(in))
	for i, r := range in {
		out[i] = cloneRevision(r)
	}
	return out
}

type HistoryEntry struct {
	Revision
	FirstRevision int `json:"firstRevision"`
	FileCount     int `json:"fileCount"`
}
type HistoryPage struct {
	Items    []HistoryEntry `json:"items"`
	Total    int            `json:"total"`
	Page     int            `json:"page"`
	PageSize int            `json:"pageSize"`
}
type HistoryDetail struct {
	Revision   Revision          `json:"revision"`
	Tags       []string          `json:"tags"`
	Difficulty Difficulty        `json:"difficulty"`
	Languages  []ProblemLanguage `json:"languages"`
	Testdata   *TestdataDraft    `json:"testdata,omitempty"`
}

// SectionRevision is an immutable independent snapshot for one editor section.
// Data contains UUID references to immutable file manifests, never file bytes.
type SectionRevision struct {
	ID               uuid.UUID       `json:"id"`
	ProblemID        uuid.UUID       `json:"-"`
	Section          string          `json:"section"`
	Version          int             `json:"version"`
	SourceRevisionID uuid.UUID       `json:"sourceRevisionId"`
	CreatedBy        uuid.UUID       `json:"createdBy"`
	Reason           string          `json:"reason"`
	CreatedAt        time.Time       `json:"createdAt"`
	Data             json.RawMessage `json:"data"`
}

type SectionHistoryPage struct {
	Items    []SectionRevision `json:"items"`
	Total    int               `json:"total"`
	Page     int               `json:"page"`
	PageSize int               `json:"pageSize"`
	Section  string            `json:"section"`
}

func validDraftSection(section string) bool {
	return section == "statement" || section == "config" || section == "testdata" || section == "acl"
}

func appendSectionRevision(p *storedProblem, section string, source uuid.UUID, actor uuid.UUID, reason string, now time.Time, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	version := 1
	for _, prior := range p.sectionHistory {
		if prior.Section == section && prior.Version >= version {
			version = prior.Version + 1
		}
	}
	p.sectionHistory = append(p.sectionHistory, SectionRevision{ID: uuid.New(), Section: section, Version: version, SourceRevisionID: source, CreatedBy: actor, Reason: reason, CreatedAt: now, Data: raw})
	return nil
}

func (p *storedProblem) sectionVersions() SectionVersions {
	v := SectionVersions{ACL: p.aclVersion()}
	for _, r := range p.sectionHistory {
		switch r.Section {
		case "statement":
			if r.Version > v.Statement {
				v.Statement = r.Version
			}
		case "config":
			if r.Version > v.Config {
				v.Config = r.Version
			}
		case "testdata":
			if r.Version > v.Testdata {
				v.Testdata = r.Version
			}
		}
	}
	return v
}

func sectionData(p *storedProblem, section string) any {
	r := p.Current()
	switch section {
	case "statement":
		return map[string]any{"branches": r.Branches}
	case "config":
		meta, langs := p.meta, p.Languages
		if r.metadata != nil {
			meta, langs = r.metadata.Meta, r.metadata.Languages
		}
		return map[string]any{"bankId": p.BankID, "typeCode": r.TypeCode, "typeConfig": r.TypeConfig, "timeLimitMs": r.TimeLimitMS, "memoryLimitKb": r.MemoryLimitKB, "tags": meta.TagNames, "difficulty": meta.Difficulty, "languages": langs}
	case "testdata":
		var draft any
		if d, ok := p.draftHistoryLast(); ok {
			draft = d
		}
		return map[string]any{"testdataRevisionId": r.TestdataID, "fileManifestId": r.FileManifestID, "draft": draft}
	default:
		return nil
	}
}

func (p *storedProblem) draftHistoryLast() (storedDraft, bool) {
	if len(p.draftHistory) == 0 {
		return storedDraft{}, false
	}
	return p.draftHistory[len(p.draftHistory)-1], true
}

func (s *Service) SectionHistory(actor uuid.UUID, slug, section string, page, size int) (SectionHistoryPage, error) {
	out := SectionHistoryPage{Items: []SectionRevision{}, Page: page, PageSize: size, Section: section}
	if !validDraftSection(section) {
		return out, ErrInvalidInput
	}
	permission := PermissionEdit
	if section == "acl" {
		permission = PermissionManage
	}
	if s.db != nil {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return out, err
		}
		defer tx.Rollback()
		if !s.CanInTransaction(tx, actor, slug, permission) {
			return out, ErrNotFound
		}
		if section == "acl" {
			if err := tx.QueryRow(`SELECT count(*) FROM problem.acl_revisions a JOIN problem.problems p ON p.id=a.problem_id WHERE p.slug=$1`, slug).Scan(&out.Total); err != nil {
				return out, err
			}
			rows, err := tx.Query(`SELECT `+aclColumns+` FROM problem.acl_revisions a JOIN problem.problems p ON p.id=a.problem_id WHERE p.slug=$1 ORDER BY a.revision_no DESC LIMIT $2 OFFSET $3`, slug, size, (page-1)*size)
			if err != nil {
				return out, err
			}
			for rows.Next() {
				var a ACLRevision
				if err := a.scan(rows); err != nil {
					rows.Close()
					return out, err
				}
				raw, e := json.Marshal(a)
				if e != nil {
					rows.Close()
					return out, e
				}
				out.Items = append(out.Items, SectionRevision{ID: a.ID, Section: "acl", Version: a.RevisionNo, CreatedBy: a.ChangedBy, Reason: a.Reason, CreatedAt: a.CreatedAt, Data: raw})
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return out, err
			}
			return out, tx.Commit()
		}
		if err := tx.QueryRow(`SELECT count(*) FROM problem.section_revisions h JOIN problem.problems p ON p.id=h.problem_id WHERE p.slug=$1 AND h.section=$2`, slug, section).Scan(&out.Total); err != nil {
			return out, err
		}
		rows, err := tx.Query(`SELECT h.id,h.section,h.revision_no,h.source_revision_id,COALESCE(h.created_by,'`+zeroID+`'),h.reason,h.created_at,h.data FROM problem.section_revisions h JOIN problem.problems p ON p.id=h.problem_id WHERE p.slug=$1 AND h.section=$2 ORDER BY h.revision_no DESC LIMIT $3 OFFSET $4`, slug, section, size, (page-1)*size)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var r SectionRevision
			var source uuid.NullUUID
			var raw []byte
			if err := rows.Scan(&r.ID, &r.Section, &r.Version, &source, &r.CreatedBy, &r.Reason, &r.CreatedAt, &raw); err != nil {
				return out, err
			}
			r.Data = json.RawMessage(raw)
			if source.Valid {
				r.SourceRevisionID = source.UUID
			}
			out.Items = append(out.Items, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return out, err
		}
		rows.Close()
		return out, tx.Commit()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, permission) {
		return out, ErrNotFound
	}
	if section == "acl" {
		all := append([]ACLRevision{}, p.aclHistory...)
		sort.Slice(all, func(i, j int) bool { return all[i].RevisionNo > all[j].RevisionNo })
		out.Total = len(all)
		start := min((page-1)*size, len(all))
		for _, a := range all[start:min(start+size, len(all))] {
			raw, e := json.Marshal(a)
			if e != nil {
				return out, e
			}
			out.Items = append(out.Items, SectionRevision{ID: a.ID, Section: "acl", Version: a.RevisionNo, CreatedBy: a.ChangedBy, Reason: a.Reason, CreatedAt: a.CreatedAt, Data: raw})
		}
		return out, nil
	}
	all := []SectionRevision{}
	for _, r := range p.sectionHistory {
		if r.Section == section {
			all = append(all, r)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Version > all[j].Version })
	out.Total = len(all)
	start := min((page-1)*size, len(all))
	out.Items = all[start:min(start+size, len(all))]
	return out, nil
}

func (s *Service) SectionHistoryDetail(actor uuid.UUID, slug, section string, id uuid.UUID) (SectionRevision, error) {
	if !validDraftSection(section) {
		return SectionRevision{}, ErrInvalidInput
	}
	permission := PermissionEdit
	if section == "acl" {
		permission = PermissionManage
	}
	if s.db != nil {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return SectionRevision{}, err
		}
		defer tx.Rollback()
		if !s.CanInTransaction(tx, actor, slug, permission) {
			return SectionRevision{}, ErrNotFound
		}
		if section == "acl" {
			var problemID uuid.UUID
			if err := tx.QueryRow(`SELECT id FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL`, slug).Scan(&problemID); err != nil {
				return SectionRevision{}, err
			}
			a, err := readACL(tx, problemID, id)
			if errors.Is(err, sql.ErrNoRows) {
				return SectionRevision{}, ErrNotFound
			}
			if err != nil {
				return SectionRevision{}, err
			}
			raw, e := json.Marshal(a)
			if e != nil {
				return SectionRevision{}, e
			}
			r := SectionRevision{ID: a.ID, ProblemID: problemID, Section: "acl", Version: a.RevisionNo, CreatedBy: a.ChangedBy, Reason: a.Reason, CreatedAt: a.CreatedAt, Data: raw}
			return r, tx.Commit()
		}
		var r SectionRevision
		var raw []byte
		err = tx.QueryRow(`SELECT p.id,h.id,h.section,h.revision_no,COALESCE(h.source_revision_id,'`+zeroID+`'),COALESCE(h.created_by,'`+zeroID+`'),h.reason,h.created_at,h.data FROM problem.section_revisions h JOIN problem.problems p ON p.id=h.problem_id WHERE p.slug=$1 AND p.deleted_at IS NULL AND h.section=$2 AND h.id=$3`, slug, section, id).Scan(&r.ProblemID, &r.ID, &r.Section, &r.Version, &r.SourceRevisionID, &r.CreatedBy, &r.Reason, &r.CreatedAt, &raw)
		r.Data = json.RawMessage(raw)
		if errors.Is(err, sql.ErrNoRows) {
			return SectionRevision{}, ErrNotFound
		}
		if err != nil {
			return r, err
		}
		return r, tx.Commit()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, permission) {
		return SectionRevision{}, ErrNotFound
	}
	if section == "acl" {
		for _, a := range p.aclHistory {
			if a.ID == id {
				raw, e := json.Marshal(a)
				if e != nil {
					return SectionRevision{}, e
				}
				return SectionRevision{ID: a.ID, ProblemID: p.ID, Section: "acl", Version: a.RevisionNo, CreatedBy: a.ChangedBy, Reason: a.Reason, CreatedAt: a.CreatedAt, Data: raw}, nil
			}
		}
		return SectionRevision{}, ErrNotFound
	}
	for _, r := range p.sectionHistory {
		if r.ID == id && r.Section == section {
			r.ProblemID = p.ID
			return r, nil
		}
	}
	return SectionRevision{}, ErrNotFound
}

// TestdataManifestSnapshots holds the immutable before/after file manifest IDs
// and originating file operation metadata for one testdata section revision.
type TestdataManifestSnapshots struct {
	ProblemID        uuid.UUID
	AfterManifestID  uuid.UUID
	BeforeManifestID uuid.UUID
	OperationID      uuid.UUID
	Action           string
}

func parseTestdataManifestID(raw json.RawMessage) uuid.UUID {
	if len(raw) == 0 {
		return uuid.Nil
	}
	var payload struct {
		FileManifestID uuid.UUID `json:"fileManifestId"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return uuid.Nil
	}
	return payload.FileManifestID
}

// TestdataSectionManifests resolves the before/after immutable file manifests
// associated with one testdata section revision.
func (s *Service) TestdataSectionManifests(actor uuid.UUID, slug string, id uuid.UUID) (TestdataManifestSnapshots, error) {
	if id == uuid.Nil {
		return TestdataManifestSnapshots{}, ErrInvalidInput
	}
	if s.db != nil {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return TestdataManifestSnapshots{}, err
		}
		defer tx.Rollback()
		if !s.CanInTransaction(tx, actor, slug, PermissionEdit) {
			return TestdataManifestSnapshots{}, ErrNotFound
		}
		var problemID, sourceID uuid.UUID
		var version int
		var raw []byte
		err = tx.QueryRow(`SELECT p.id,h.revision_no,COALESCE(h.source_revision_id,'`+zeroID+`'),h.data FROM problem.section_revisions h JOIN problem.problems p ON p.id=h.problem_id WHERE p.slug=$1 AND p.deleted_at IS NULL AND h.section='testdata' AND h.id=$2`, slug, id).Scan(&problemID, &version, &sourceID, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return TestdataManifestSnapshots{}, ErrNotFound
		}
		if err != nil {
			return TestdataManifestSnapshots{}, err
		}
		out := TestdataManifestSnapshots{
			ProblemID:       problemID,
			AfterManifestID: parseTestdataManifestID(raw),
		}
		var sourceManifest uuid.UUID
		if sourceID != uuid.Nil {
			err = tx.QueryRow(`SELECT COALESCE(file_manifest_id,'`+zeroID+`'),COALESCE(operation_id,'`+zeroID+`'),action FROM problem.revisions WHERE problem_id=$1 AND id=$2`, problemID, sourceID).Scan(&sourceManifest, &out.OperationID, &out.Action)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return TestdataManifestSnapshots{}, err
			}
			if out.AfterManifestID == uuid.Nil {
				out.AfterManifestID = sourceManifest
			}
		}
		if strings.HasPrefix(out.Action, "files_") && out.OperationID != uuid.Nil {
			err = tx.QueryRow(`SELECT COALESCE((SELECT file_manifest_id FROM problem.revisions WHERE problem_id=$1 AND revision_no<(SELECT min(revision_no) FROM problem.revisions WHERE problem_id=$1 AND operation_id=$2) ORDER BY revision_no DESC LIMIT 1),'`+zeroID+`')`, problemID, out.OperationID).Scan(&out.BeforeManifestID)
			if err != nil {
				return TestdataManifestSnapshots{}, err
			}
		} else {
			var priorRaw []byte
			err = tx.QueryRow(`SELECT data FROM problem.section_revisions WHERE problem_id=$1 AND section='testdata' AND revision_no<$2 ORDER BY revision_no DESC LIMIT 1`, problemID, version).Scan(&priorRaw)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return TestdataManifestSnapshots{}, err
			}
			if err == nil {
				out.BeforeManifestID = parseTestdataManifestID(priorRaw)
			}
		}
		return out, tx.Commit()
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return TestdataManifestSnapshots{}, ErrNotFound
	}
	var target *SectionRevision
	var prior *SectionRevision
	for i := range p.sectionHistory {
		item := p.sectionHistory[i]
		if item.Section != "testdata" {
			continue
		}
		if item.ID == id {
			copyItem := item
			target = &copyItem
			continue
		}
		if target == nil || item.Version < target.Version {
			if prior == nil || item.Version > prior.Version {
				copyItem := item
				prior = &copyItem
			}
		}
	}
	if target == nil {
		return TestdataManifestSnapshots{}, ErrNotFound
	}
	// Ensure prior actually has version < target.Version even if sectionHistory wasn't strictly sorted.
	prior = nil
	for i := range p.sectionHistory {
		item := p.sectionHistory[i]
		if item.Section == "testdata" && item.Version < target.Version {
			if prior == nil || item.Version > prior.Version {
				copyItem := item
				prior = &copyItem
			}
		}
	}
	out := TestdataManifestSnapshots{
		ProblemID:       p.ID,
		AfterManifestID: parseTestdataManifestID(target.Data),
	}
	if target.SourceRevisionID != uuid.Nil {
		for _, rev := range p.revisions {
			if rev.ID == target.SourceRevisionID {
				out.Action = rev.Action
				out.OperationID = rev.OperationID
				if out.AfterManifestID == uuid.Nil {
					out.AfterManifestID = rev.FileManifestID
				}
				break
			}
		}
	}
	if strings.HasPrefix(out.Action, "files_") && out.OperationID != uuid.Nil {
		first := -1
		for _, rev := range p.revisions {
			if rev.OperationID == out.OperationID && (first < 0 || rev.RevisionNo < first) {
				first = rev.RevisionNo
			}
		}
		bestNo := 0
		for _, rev := range p.revisions {
			if rev.RevisionNo < first && rev.RevisionNo > bestNo {
				bestNo = rev.RevisionNo
				out.BeforeManifestID = rev.FileManifestID
			}
		}
	} else if prior != nil {
		out.BeforeManifestID = parseTestdataManifestID(prior.Data)
	}
	return out, nil
}

// Convert only the detached copy being restored. Historical evidence and
// verbatim sample input/output must never be rewritten.
var historicalAssetLink = regexp.MustCompile(`(` + statementLinkPrefix + `)/files/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})/raw([\s)>]|$)`)

func upgradeRestoredLinks(branches []LocalizedContent) {
	rewrite := func(text string) string {
		return historicalAssetLink.ReplaceAllString(text, "${1}/assets/${2}${3}")
	}
	for i := range branches {
		b := &branches[i]
		b.Statement = rewrite(b.Statement)
		b.InputSpec = rewrite(b.InputSpec)
		b.OutputSpec = rewrite(b.OutputSpec)
		b.Constraints = rewrite(b.Constraints)
		for j := range b.Samples {
			b.Samples[j].Explanation = rewrite(b.Samples[j].Explanation)
		}
		for j := range b.Sections {
			section := &b.Sections[j]
			section.Markdown = rewrite(section.Markdown)
			if section.Sample != nil {
				section.Sample.Explanation = rewrite(section.Sample.Explanation)
			}
		}
	}
}

func (s *Service) RestoreSection(actor uuid.UUID, slug, section string, id uuid.UUID, expected int, reason string) (EditorAcknowledgement, error) {
	if !validDraftSection(section) || expected < 0 || !validRevisionReason(reason) {
		return EditorAcknowledgement{}, ErrInvalidInput
	}
	if section == "acl" {
		if expected < 1 {
			return EditorAcknowledgement{}, ErrInvalidInput
		}
		if _, err := s.RestoreACL(actor, slug, id, expected, reason); err != nil {
			return EditorAcknowledgement{}, err
		}
		if s.db != nil {
			snapshot, err := s.Editor(actor, slug)
			if err != nil {
				return EditorAcknowledgement{}, err
			}
			return EditorAcknowledgement{Version: snapshot.Version, SectionVersions: snapshot.SectionVersions, RevisionID: snapshot.CurrentRevision.ID, PublishedRevisionID: snapshot.PublishedRevisionID, UpdatedAt: snapshot.UpdatedAt}, nil
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		p := s.problemBySlugLocked(slug)
		if p == nil {
			return EditorAcknowledgement{}, ErrNotFound
		}
		return ack(p), nil
	}
	if expected < 1 {
		return EditorAcknowledgement{}, ErrInvalidInput
	}
	if s.db != nil {
		var out EditorAcknowledgement
		err := s.runDatabase(slug, actor, true, "RestoreSection", reason, func(next *Service) error {
			var err error
			out, err = next.RestoreSection(actor, slug, section, id, expected, reason)
			return err
		})
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return EditorAcknowledgement{}, ErrNotFound
	}
	if p.sectionVersions().get(section) != expected {
		return EditorAcknowledgement{}, ErrRevisionConflict
	}
	var target SectionRevision
	if s.transaction != nil {
		var raw []byte
		err := s.transaction.QueryRow(`SELECT id,section,revision_no,COALESCE(source_revision_id,'`+zeroID+`'),COALESCE(created_by,'`+zeroID+`'),reason,created_at,data FROM problem.section_revisions WHERE problem_id=$1 AND section=$2 AND id=$3`, p.ID, section, id).Scan(&target.ID, &target.Section, &target.Version, &target.SourceRevisionID, &target.CreatedBy, &target.Reason, &target.CreatedAt, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return EditorAcknowledgement{}, ErrNotFound
		}
		if err != nil {
			return EditorAcknowledgement{}, err
		}
		target.Data = json.RawMessage(raw)
	} else {
		found := false
		for i := range p.sectionHistory {
			if p.sectionHistory[i].ID == id && p.sectionHistory[i].Section == section {
				target = p.sectionHistory[i]
				found = true
				break
			}
		}
		if !found {
			return EditorAcknowledgement{}, ErrNotFound
		}
	}
	r := cloneRevision(p.Current())
	switch section {
	case "statement":
		var data struct {
			Branches []LocalizedContent `json:"branches"`
		}
		if err := json.Unmarshal(target.Data, &data); err != nil {
			return EditorAcknowledgement{}, ErrInvalidInput
		}
		upgradeRestoredLinks(data.Branches)
		branches, err := s.normalizeBranches(data.Branches)
		if err != nil {
			return EditorAcknowledgement{}, ErrInvalidInput
		}
		if _, err := s.validateStatementAttachments(actor, slug, branches, false); err != nil {
			return EditorAcknowledgement{}, err
		}
		r.Branches = branches
	case "config":
		var data struct {
			BankID        uuid.UUID         `json:"bankId"`
			TypeCode      string            `json:"typeCode"`
			TypeConfig    map[string]any    `json:"typeConfig"`
			TimeLimitMS   int               `json:"timeLimitMs"`
			MemoryLimitKB int               `json:"memoryLimitKb"`
			Tags          []string          `json:"tags"`
			Difficulty    Difficulty        `json:"difficulty"`
			Languages     []ProblemLanguage `json:"languages"`
		}
		if err := json.Unmarshal(target.Data, &data); err != nil {
			return EditorAcknowledgement{}, ErrInvalidInput
		}
		if data.BankID != p.BankID || !s.validTypeLocked(data.TypeCode, data.TypeConfig) || !validLimits(data.TimeLimitMS, data.MemoryLimitKB) || !validDifficulty(data.Difficulty) || ValidateProblemLanguages(data.Languages) != nil || len(data.Tags) > MaxTagsPerProblem {
			return EditorAcknowledgement{}, ErrInvalidInput
		}
		names := make([]string, 0, len(data.Tags))
		seen := map[string]bool{}
		for _, raw := range data.Tags {
			name, err := normalizeTagName(raw)
			if err != nil || seen[strings.ToLower(name)] {
				return EditorAcknowledgement{}, ErrInvalidInput
			}
			seen[strings.ToLower(name)] = true
			names = append(names, s.ensureTagLocked(name))
		}
		r.TypeCode = data.TypeCode
		r.TypeConfig = cloneMap(data.TypeConfig)
		r.TimeLimitMS = data.TimeLimitMS
		r.MemoryLimitKB = data.MemoryLimitKB
		meta := cloneMetadata(metadataOf(p))
		meta.Meta.TagNames = names
		meta.Meta.Difficulty = data.Difficulty
		r.metadata = meta
		p.Languages = append([]ProblemLanguage{}, data.Languages...)
	case "testdata":
		var data struct {
			TestdataRevisionID uuid.UUID       `json:"testdataRevisionId"`
			FileManifestID     uuid.UUID       `json:"fileManifestId"`
			Draft              json.RawMessage `json:"draft"`
		}
		if err := json.Unmarshal(target.Data, &data); err != nil {
			return EditorAcknowledgement{}, ErrInvalidInput
		}
		if data.TestdataRevisionID != uuid.Nil {
			var d storedDraft
			if len(data.Draft) == 0 || json.Unmarshal(data.Draft, &d) != nil {
				return EditorAcknowledgement{}, ErrInvalidInput
			}
			p.draftHistory = append(p.draftHistory, d)
		}
		r.TestdataID = data.TestdataRevisionID
		r.FileManifestID = data.FileManifestID
	}
	r.ID = uuid.New()
	r.RevisionNo = p.nextRevisionNo()
	r.State = StateDraft
	r.PublishedAt = nil
	r.CreatedBy = actor
	r.CreatedAt = time.Now().UTC()
	r.Reason = strings.TrimSpace(reason)
	r.Action = "restore_" + section
	r.OperationID = uuid.New()
	if _, err := s.commitRevisionLocked(actor, p, r); err != nil {
		return EditorAcknowledgement{}, err
	}
	return ack(p), nil
}

func (s *Service) History(actor uuid.UUID, slug, kind string, page, size int) (HistoryPage, error) {
	out := HistoryPage{Items: []HistoryEntry{}, Page: page, PageSize: size}
	if !s.Can(actor, slug, PermissionEdit) {
		return out, ErrNotFound
	}
	if kind != "" && kind != "files" {
		return out, ErrInvalidInput
	}
	if s.db != nil {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return out, err
		}
		defer tx.Rollback()
		condition := ""
		if kind == "files" {
			condition = " AND r.action LIKE 'files_%'"
		}
		prefix := `WITH grouped AS(SELECT r.operation_id,min(r.revision_no) first,max(r.revision_no) last FROM problem.revisions r JOIN problem.problems p ON p.id=r.problem_id WHERE p.slug=$1` + condition + ` GROUP BY r.operation_id)`
		if err := tx.QueryRow(prefix+` SELECT count(*) FROM grouped`, slug).Scan(&out.Total); err != nil {
			return out, err
		}
		rows, err := tx.Query(prefix+` SELECT r.id,r.problem_id,r.revision_no,r.state,COALESCE(r.created_by,'`+zeroID+`'),r.reason,r.created_at,r.published_at,COALESCE(r.testdata_id,'`+zeroID+`'),COALESCE(r.file_manifest_id,'`+zeroID+`'),r.action,r.operation_id,r.content_id,c.summary,g.first,COALESCE(f.file_count,0)
 FROM grouped g JOIN problem.problems p ON p.slug=$1 JOIN problem.revisions r ON r.problem_id=p.id AND r.revision_no=g.last JOIN problem.content_versions c ON c.id=r.content_id LEFT JOIN storage.problem_file_revisions f ON f.id=r.file_manifest_id ORDER BY g.last DESC LIMIT $2 OFFSET $3`, slug, size, (page-1)*size)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var e HistoryEntry
			var cid uuid.UUID
			var raw []byte
			if err := rows.Scan(&e.ID, &e.ProblemID, &e.RevisionNo, &e.State, &e.CreatedBy, &e.Reason, &e.CreatedAt, &e.PublishedAt, &e.TestdataID, &e.FileManifestID, &e.Action, &e.OperationID, &cid, &raw, &e.FirstRevision, &e.FileCount); err != nil {
				return out, err
			}
			var d contentDocument
			if err := json.Unmarshal(raw, &d); err != nil {
				return out, err
			}
			d.apply(&e.Revision)
			out.Items = append(out.Items, e)
		}
		if err := rows.Err(); err != nil {
			return out, err
		}
		rows.Close()
		return out, tx.Commit()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil {
		return out, ErrNotFound
	}
	byOp := map[uuid.UUID]*HistoryEntry{}
	for _, r := range p.revisions {
		if kind == "files" && !strings.HasPrefix(r.Action, "files_") {
			continue
		}
		op := r.OperationID
		if op == uuid.Nil {
			op = r.ID
		}
		entry, ok := byOp[op]
		if !ok {
			entry = &HistoryEntry{Revision: cloneRevision(r), FirstRevision: r.RevisionNo}
			byOp[op] = entry
		} else {
			if r.RevisionNo < entry.FirstRevision {
				entry.FirstRevision = r.RevisionNo
			}
			if r.RevisionNo > entry.RevisionNo {
				entry.Revision = cloneRevision(r)
			}
		}
	}
	all := []HistoryEntry{}
	for _, entry := range byOp {
		entry.Revision.TypeConfig = map[string]any{}
		for i, b := range entry.Branches {
			entry.Branches[i] = LocalizedContent{Branch: b.Branch, Language: b.Language, Title: b.Title}
		}
		all = append(all, *entry)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].RevisionNo > all[j].RevisionNo })
	out.Total = len(all)
	start := min((page-1)*size, len(all))
	out.Items = all[start:min(start+size, len(all))]
	return out, nil
}

func (s *Service) HistoryDetail(actor uuid.UUID, slug string, id uuid.UUID) (HistoryDetail, error) {
	if !s.Can(actor, slug, PermissionEdit) {
		return HistoryDetail{}, ErrNotFound
	}
	var r Revision
	var draft *TestdataDraft
	if s.db != nil {
		var err error
		r, _, err = scanRevision(s.db.QueryRow(revisionSelect+` JOIN problem.problems p ON p.id=r.problem_id WHERE p.slug=$1 AND r.id=$2`, slug, id))
		if errors.Is(err, sql.ErrNoRows) {
			return HistoryDetail{}, ErrNotFound
		}
		if err != nil {
			return HistoryDetail{}, err
		}
		if r.TestdataID != uuid.Nil {
			var raw []byte
			if err := s.db.QueryRow(`SELECT draft FROM problem.testdata WHERE problem_id=$1 AND id=$2`, r.ProblemID, r.TestdataID).Scan(&raw); err != nil {
				return HistoryDetail{}, err
			}
			var d storedDraft
			if err := json.Unmarshal(raw, &d); err != nil {
				return HistoryDetail{}, err
			}
			v := storedDraftView(r.RevisionNo, d)
			draft = &v
		}
	}
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		p := s.problemBySlugLocked(slug)
		found := false
		for _, v := range p.revisions {
			if v.ID == id {
				r = cloneRevision(v)
				found = true
				break
			}
		}
		if !found {
			return HistoryDetail{}, ErrNotFound
		}
		if d, ok := s.draftComponents[r.TestdataID]; ok {
			v := storedDraftView(r.RevisionNo, d)
			draft = &v
		}
	}
	out := HistoryDetail{Revision: r, Testdata: draft}
	if r.metadata != nil {
		out.Tags = append([]string{}, r.metadata.Meta.TagNames...)
		out.Difficulty = r.metadata.Meta.Difficulty
		out.Languages = append([]ProblemLanguage{}, r.metadata.Languages...)
	}
	return out, nil
}

func (s *Service) RestoreEditor(actor uuid.UUID, slug string, id uuid.UUID, expected int, modules []string, reason string) (EditorAcknowledgement, error) {
	if s.db != nil {
		var out EditorAcknowledgement
		err := s.runDatabase(slug, actor, true, "RestoreEditor", reason, func(next *Service) error {
			var err error
			out, err = next.RestoreEditor(actor, slug, id, expected, modules, reason)
			return err
		})
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return EditorAcknowledgement{}, ErrNotFound
	}
	if p.Current().RevisionNo != expected {
		return EditorAcknowledgement{}, ErrRevisionConflict
	}
	if strings.TrimSpace(reason) == "" || !validRevisionReason(reason) {
		return EditorAcknowledgement{}, ErrInvalidInput
	}
	var target Revision
	found := false
	if s.transaction != nil {
		var err error
		target, _, err = scanRevision(s.transaction.QueryRow(revisionSelect+` WHERE r.problem_id=$1 AND r.id=$2`, p.ID, id))
		if errors.Is(err, sql.ErrNoRows) {
			return EditorAcknowledgement{}, ErrNotFound
		}
		if err != nil {
			return EditorAcknowledgement{}, err
		}
		found = true
	} else {
		for _, r := range p.revisions {
			if r.ID == id {
				target = cloneRevision(r)
				found = true
				break
			}
		}
	}
	if !found {
		return EditorAcknowledgement{}, ErrNotFound
	}
	selected := map[string]bool{}
	if len(modules) == 0 {
		modules = []string{"statement", "configuration", "metadata", "testdata", "files"}
	}
	for _, m := range modules {
		if m != "statement" && m != "configuration" && m != "metadata" && m != "testdata" && m != "files" {
			return EditorAcknowledgement{}, ErrInvalidInput
		}
		selected[m] = true
	}
	r := cloneRevision(p.Current())
	if selected["statement"] {
		r.Branches = cloneBranches(target.Branches)
	}
	if selected["configuration"] {
		r.TypeCode = target.TypeCode
		r.TypeConfig = cloneMap(target.TypeConfig)
		r.TimeLimitMS = target.TimeLimitMS
		r.MemoryLimitKB = target.MemoryLimitKB
	}
	if selected["metadata"] {
		r.metadata = cloneMetadata(target.metadata)
	}
	if selected["testdata"] {
		r.TestdataID = target.TestdataID
		if d, ok := s.draftComponents[r.TestdataID]; ok {
			p.draftHistory = []storedDraft{d}
		}
	}
	if selected["files"] {
		r.FileManifestID = target.FileManifestID
	}
	if selected["statement"] {
		upgradeRestoredLinks(r.Branches)
		branches, err := s.normalizeBranches(r.Branches)
		if err != nil {
			return EditorAcknowledgement{}, err
		}
		if _, err := s.validateStatementAttachments(actor, slug, branches, false); err != nil {
			return EditorAcknowledgement{}, err
		}
		r.Branches = branches
	}
	r.ID = uuid.New()
	r.RevisionNo = p.nextRevisionNo()
	r.CreatedBy = actor
	r.CreatedAt = time.Now().UTC()
	r.PublishedAt = nil
	r.State = StateDraft
	r.Action = "restore"
	if selected["files"] && r.FileManifestID != p.Current().FileManifestID {
		r.Action = "files_restore"
	}
	r.OperationID = uuid.New()
	r.Reason = reason
	if _, err := s.commitRevisionLocked(actor, p, r); err != nil {
		return EditorAcknowledgement{}, err
	}
	return ack(p), nil
}
