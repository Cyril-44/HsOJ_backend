package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
		branches, err := s.normalizeBranches(r.Branches)
		if err != nil {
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

// FileHistoryReferences reads only revision references; testcase bodies stay lazy.
func (s *Service) FileHistoryReferences(actor uuid.UUID, slug string, id uuid.UUID) (Revision, uuid.UUID, error) {
	if !s.Can(actor, slug, PermissionEdit) {
		return Revision{}, uuid.Nil, ErrNotFound
	}
	if s.db != nil {
		r := Revision{ID: id}
		err := s.db.QueryRow(`SELECT r.problem_id,r.revision_no,COALESCE(r.file_manifest_id,'`+zeroID+`'),r.operation_id,r.action FROM problem.revisions r JOIN problem.problems p ON p.id=r.problem_id WHERE p.slug=$1 AND r.id=$2`, slug, id).Scan(&r.ProblemID, &r.RevisionNo, &r.FileManifestID, &r.OperationID, &r.Action)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = ErrNotFound
			}
			return r, uuid.Nil, err
		}
		if !strings.HasPrefix(r.Action, "files_") {
			return Revision{}, uuid.Nil, ErrNotFound
		}
		var prior uuid.UUID
		err = s.db.QueryRow(`SELECT COALESCE((SELECT file_manifest_id FROM problem.revisions WHERE problem_id=$1 AND revision_no<(SELECT min(revision_no) FROM problem.revisions WHERE problem_id=$1 AND operation_id=$2) ORDER BY revision_no DESC LIMIT 1),'`+zeroID+`')`, r.ProblemID, r.OperationID).Scan(&prior)
		return r, prior, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	var r Revision
	for _, v := range p.revisions {
		if v.ID == id {
			r = v
			break
		}
	}
	if r.ID == uuid.Nil {
		return r, uuid.Nil, ErrNotFound
	}
	if !strings.HasPrefix(r.Action, "files_") {
		return Revision{}, uuid.Nil, ErrNotFound
	}
	first := r.RevisionNo
	for _, v := range p.revisions {
		if v.OperationID == r.OperationID && v.RevisionNo < first {
			first = v.RevisionNo
		}
	}
	var prior Revision
	for _, v := range p.revisions {
		if v.RevisionNo < first && v.RevisionNo > prior.RevisionNo {
			prior = v
		}
	}
	return cloneRevision(r), prior.FileManifestID, nil
}
