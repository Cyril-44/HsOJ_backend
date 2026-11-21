package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

func (s *Service) CanInTransaction(tx *sql.Tx, actor uuid.UUID, slug string, permission Permission) bool {
	if tx == nil {
		return s.Can(actor, slug, permission)
	}
	prefix, args := s.directoryRights(actor, directoryCandidates(ListFilter{}, slug))
	column := "can_view"
	if permission == PermissionEdit {
		column = "can_edit"
	}
	if permission == PermissionManage {
		column = "owner"
	}
	var allowed bool
	err := tx.QueryRow(prefix+` SELECT `+column+` FROM rights`, args...).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		panic(err)
	}
	return allowed
}
func (s *Service) EditableFileReferencesInTx(actor uuid.UUID, slug string, ids []uuid.UUID, tx *sql.Tx) (map[uuid.UUID][]FileReference, error) {
	if tx == nil {
		return s.EditableFileReferences(actor, slug, ids)
	}
	bound := &Service{db: s.db, transaction: tx}
	return bound.EditableFileReferences(actor, slug, ids)
}

// Called inside storage's existing transaction after its immutable manifest
// has been inserted. Content publication is deliberately a separate action.
func (s *Service) RecordFileRevision(ctx context.Context, tx *sql.Tx, actor uuid.UUID, slug string, manifest, operation uuid.UUID, action, reason string, expectedRevision int) (int, bool, error) {
	if tx == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		p := s.problemBySlugLocked(slug)
		if p == nil || !s.canLocked(actor, p, PermissionEdit) {
			return 0, false, ErrNotFound
		}
		if expectedRevision > 0 && p.sectionVersions().Testdata != expectedRevision {
			return 0, true, nil
		}
		r := cloneRevision(p.Current())
		r.ID = uuid.New()
		r.RevisionNo = p.nextRevisionNo()
		r.FileManifestID = manifest
		r.OperationID = operation
		r.Action = "files_" + action
		r.State = StateDraft
		r.PublishedAt = nil
		r.CreatedBy = actor
		r.CreatedAt = time.Now().UTC()
		r.Reason = reason
		if _, err := s.commitRevisionLocked(actor, p, r); err != nil {
			return 0, false, err
		}
		return p.sectionVersions().Testdata, false, nil
	}
	if !s.CanInTransaction(tx, actor, slug, PermissionEdit) {
		return 0, false, ErrNotFound
	}
	var problemID, head uuid.UUID
	if err := tx.QueryRowContext(ctx, `SELECT id,current_revision_id FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL FOR UPDATE`, slug).Scan(&problemID, &head); err != nil {
		return 0, false, err
	}
	r, cid, err := scanRevision(tx.QueryRowContext(ctx, revisionSelect+` WHERE r.id=$1 AND r.problem_id=$2`, head, problemID))
	if err != nil {
		return 0, false, err
	}
	var currentSectionVersion int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0) FROM problem.section_revisions WHERE problem_id=$1 AND section='testdata'`, problemID).Scan(&currentSectionVersion); err != nil {
		return 0, false, err
	}
	if expectedRevision > 0 && currentSectionVersion != expectedRevision {
		return 0, true, nil
	}
	r.ID = uuid.New()
	r.RevisionNo++
	r.FileManifestID = manifest
	r.OperationID = operation
	r.Action = "files_" + action
	r.CreatedBy = actor
	r.CreatedAt = time.Now().UTC()
	r.State = StateDraft
	r.PublishedAt = nil
	r.Reason = reason
	if _, err := tx.ExecContext(ctx, `INSERT INTO problem.revisions(id,problem_id,revision_no,content_id,testdata_id,file_manifest_id,action,operation_id,state,created_by,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'draft',$9,$10,$11)`, r.ID, problemID, r.RevisionNo, cid, nullableID(r.TestdataID), manifest, r.Action, operation, actor, reason, r.CreatedAt); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE problem.problems SET current_revision_id=$2,updated_at=$3 WHERE id=$1`, problemID, r.ID, r.CreatedAt); err != nil {
		return 0, false, err
	}
	var draft any
	if r.TestdataID != uuid.Nil {
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT draft FROM problem.testdata WHERE problem_id=$1 AND id=$2`, problemID, r.TestdataID).Scan(&raw); err == nil {
			draft = json.RawMessage(raw)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
	}
	payload, err := json.Marshal(map[string]any{"testdataRevisionId": r.TestdataID, "fileManifestId": manifest, "draft": draft})
	if err != nil {
		return 0, false, err
	}
	sectionVersion := currentSectionVersion + 1
	if _, err := tx.ExecContext(ctx, `INSERT INTO problem.section_revisions(id,problem_id,section,revision_no,source_revision_id,created_by,reason,created_at,data) VALUES($1,$2,'testdata',$3,$4,$5,$6,$7,$8)`, uuid.New(), problemID, sectionVersion, r.ID, actor, reason, r.CreatedAt, payload); err != nil {
		return 0, false, err
	}
	before, _ := json.Marshal(map[string]any{"currentRevisionId": head})
	after, _ := json.Marshal(map[string]any{"currentRevisionId": r.ID})
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit.row_history(change_id,table_name,parent_id,entity_id,before_data,after_data,actor_id,action,reason) VALUES($1,'problem.problems','',$2,$3,$4,$5,$6,$7)`, operation, problemID.String(), before, after, actor, r.Action, reason); err != nil {
		return 0, false, err
	}
	return sectionVersion, false, nil
}

func (s *Service) CurrentFileManifest(slug string) uuid.UUID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil {
		return uuid.Nil
	}
	return p.Current().FileManifestID
}
