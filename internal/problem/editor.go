package problem

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
)

type EditorSnapshot struct {
	ProblemSummary
	Version     int                 `json:"version"`
	Permissions *ProblemPermissions `json:"permissions"`
}
type EditorAcknowledgement struct {
	Version             int       `json:"version"`
	RevisionID          uuid.UUID `json:"revisionId"`
	PublishedRevisionID uuid.UUID `json:"publishedRevisionId"`
	UpdatedAt           time.Time `json:"updatedAt"`
}
type EditorTestdata struct {
	SubtaskMode bool         `json:"subtaskMode"`
	Groups      []DraftGroup `json:"groups"`
}
type EditorPatch struct {
	ExpectedRevision int `json:"expectedRevision"`
	ProblemUpdate
	Metadata *ProblemMetaUpdate `json:"metadata,omitempty"`
	Testdata *EditorTestdata    `json:"testdata,omitempty"`
}

func ack(p *storedProblem) EditorAcknowledgement {
	return EditorAcknowledgement{p.Current().RevisionNo, p.CurrentRevisionID, p.PublishedRevisionID, p.UpdatedAt}
}

func (s *Service) Editor(actor uuid.UUID, slug string) (EditorSnapshot, error) {
	if s.db == nil {
		if !s.Can(actor, slug, PermissionEdit) {
			return EditorSnapshot{}, ErrNotFound
		}
		detail, err := s.SystemProblem(slug)
		if err != nil {
			return EditorSnapshot{}, err
		}
		if detail.DeletedAt != nil {
			return EditorSnapshot{}, ErrNotFound
		}
		return EditorSnapshot{detail.ProblemSummary, detail.CurrentRevision.RevisionNo, &ProblemPermissions{true, s.Can(actor, slug, PermissionManage)}}, nil
	}
	prefix, args := s.directoryRights(actor, directoryCandidates(ListFilter{}, slug))
	var pr, rr, br []byte
	var owner bool
	err := s.db.QueryRow(prefix+` SELECT jsonb_build_object('id',p.id,'slug',p.slug,'ownerId',p.owner_id,'bankId',p.bank_id,'currentRevisionId',r.id,'publishedRevisionId',p.published_revision_id,'createdAt',p.created_at,'updatedAt',p.updated_at),
 c.data||jsonb_build_object('id',r.id,'problemId',p.id,'revisionNo',r.revision_no,'state',r.state,'createdBy',r.created_by,'createdAt',r.created_at,'publishedAt',r.published_at,'testdataRevisionId',r.testdata_id,'fileManifestId',r.file_manifest_id),b.data,p.owner
 FROM rights p JOIN problem.revisions r ON r.id=p.current_revision_id JOIN problem.content_versions c ON c.id=r.content_id LEFT JOIN problem.banks b ON b.id=p.bank_id WHERE p.can_edit`, args...).Scan(&pr, &rr, &br, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return EditorSnapshot{}, ErrNotFound
	}
	if err != nil {
		return EditorSnapshot{}, err
	}
	summary, err := decodeSummary(pr, rr, br)
	if err != nil {
		return EditorSnapshot{}, err
	}
	return EditorSnapshot{summary, summary.CurrentRevision.RevisionNo, &ProblemPermissions{true, owner}}, nil
}

func (s *Service) PatchEditor(actor uuid.UUID, slug string, input EditorPatch) (EditorAcknowledgement, error) {
	if s.db != nil {
		// Storage IO happens before opening the row transaction; the permission and
		// expected revision are checked again under the problem's write lock.
		if !s.Can(actor, slug, PermissionEdit) {
			return EditorAcknowledgement{}, ErrNotFound
		}
		if input.Branches != nil {
			branches, err := s.normalizeBranches(*input.Branches)
			if err != nil {
				return EditorAcknowledgement{}, err
			}
			input.Branches = &branches
		}
		if input.TypeConfig != nil {
			config, err := s.materializeTypeConfigLocked(actor, slug, *input.TypeConfig)
			if err != nil {
				return EditorAcknowledgement{}, err
			}
			input.TypeConfig = &config
		}
		if input.Testdata != nil {
			current, err := s.Editor(actor, slug)
			if err != nil {
				return EditorAcknowledgement{}, err
			}
			code := current.CurrentRevision.TypeCode
			if input.TypeCode != nil {
				code = *input.TypeCode
			}
			normalizer := &Service{testAssetStore: s.testAssetStore, types: map[string]TypeDefinition{code: {Code: code, IsEnabled: true}}}
			groups, err := normalizer.normalizeDraftAssetsLocked(actor, slug, code, input.Testdata.Groups)
			if err != nil {
				return EditorAcknowledgement{}, err
			}
			copy := *input.Testdata
			copy.Groups = groups
			input.Testdata = &copy
		}
		var out EditorAcknowledgement
		err := s.runDatabase(slug, actor, true, "PatchEditor", input.Reason, func(next *Service) error { var err error; out, err = next.PatchEditor(actor, slug, input); return err })
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return EditorAcknowledgement{}, ErrNotFound
	}
	if p.Current().RevisionNo != input.ExpectedRevision {
		return EditorAcknowledgement{}, ErrRevisionConflict
	}
	if !validRevisionReason(input.Reason) {
		return EditorAcknowledgement{}, ErrInvalidInput
	}
	staged := s.stageProblem(p)
	work := staged.problems[p.ID]
	if input.Metadata != nil {
		if _, err := staged.ProblemMetaUpdateRequest(actor, slug, *input.Metadata); err != nil {
			return EditorAcknowledgement{}, err
		}
	}
	if input.Branches != nil || input.TypeCode != nil || input.TypeConfig != nil || input.TimeLimitMS != nil || input.MemoryLimitKB != nil {
		if _, err := staged.UpdateProblem(actor, slug, input.ProblemUpdate); err != nil {
			return EditorAcknowledgement{}, err
		}
	}
	dataChanged := false
	if input.Testdata != nil {
		groups, err := staged.normalizeDraftAssetsLocked(actor, slug, work.Current().TypeCode, input.Testdata.Groups)
		if err != nil {
			return EditorAcknowledgement{}, err
		}
		old := staged.draftViewLocked(work)
		dataChanged = old.SubtaskMode != input.Testdata.SubtaskMode || old.TypeCode != work.Current().TypeCode || !reflect.DeepEqual(old.Groups, groups)
		if dataChanged {
			work.draftHistory = append(work.draftHistory, storedDraft{TypeCode: work.Current().TypeCode, SubtaskMode: input.Testdata.SubtaskMode, Groups: groups, Reason: input.Reason, UpdatedAt: time.Now().UTC(), UpdatedBy: actor})
		}
	}
	beforeDoc, afterDoc := documentOf(p.Current()), documentOf(work.Current())
	if reflect.DeepEqual(beforeDoc, afterDoc) && !dataChanged {
		return ack(p), nil
	}
	final := cloneRevision(work.Current())
	final.ID = uuid.New()
	final.RevisionNo = p.nextRevisionNo()
	final.State = StateDraft
	final.PublishedAt = nil
	final.CreatedBy = actor
	final.CreatedAt = time.Now().UTC()
	final.Reason = strings.TrimSpace(input.Reason)
	final.Action = "edit"
	final.OperationID = uuid.New()
	if dataChanged {
		final.TestdataID = uuid.New()
		staged.draftComponents[final.TestdataID] = work.draftHistory[len(work.draftHistory)-1]
		final.Action = "edit_testdata"
	}
	work.revisions = append(cloneRevisionHistory(p.revisions), final)
	work.CurrentRevisionID = final.ID
	work.UpdatedAt = final.CreatedAt
	s.problems[p.ID] = work
	s.tagsByKey = staged.tagsByKey
	s.draftComponents = staged.draftComponents
	return ack(work), nil
}

func (s *Service) stageProblem(p *storedProblem) *Service {
	work := NewService(s.identities)
	work.banks = s.banks
	work.banksBySlug = s.banksBySlug
	work.types = s.types
	work.typeOrder = s.typeOrder
	work.testAssetStore = s.testAssetStore
	work.statementPDFValidator = s.statementPDFValidator
	work.tagLookup = s.tagLookup
	work.tagsByKey = map[string]Tag{}
	for k, v := range s.tagsByKey {
		work.tagsByKey[k] = v
	}
	copy := *p
	copy.revisions = cloneRevisionHistory(p.revisions)
	copy.meta = cloneMetadata(metadataOf(p)).Meta
	copy.Languages = append([]ProblemLanguage{}, p.Languages...)
	copy.grants = cloneGrants(p.grants)
	copy.aclHistory = append([]ACLRevision{}, p.aclHistory...)
	copy.draftHistory = append([]storedDraft{}, p.draftHistory...)
	for i := range copy.draftHistory {
		copy.draftHistory[i].Groups = cloneDraftGroups(copy.draftHistory[i].Groups)
	}
	work.problems = map[uuid.UUID]*storedProblem{p.ID: &copy}
	work.problemsBySlug = map[string]uuid.UUID{p.Slug: p.ID}
	for id, d := range s.draftComponents {
		work.draftComponents[id] = d
	}
	for id, data := range s.testdata {
		work.testdata[id] = data
	}
	for id, ids := range s.problemTestData {
		work.problemTestData[id] = append([]uuid.UUID{}, ids...)
	}
	return work
}

func (s *Service) PublishEditor(actor uuid.UUID, slug string, expected int, reason string) (EditorAcknowledgement, error) {
	if s.db != nil {
		var out EditorAcknowledgement
		err := s.runDatabase(slug, actor, true, "PublishEditor", reason, func(next *Service) error {
			var err error
			out, err = next.PublishEditor(actor, slug, expected, reason)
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
	if p.CurrentRevisionID == p.PublishedRevisionID {
		return ack(p), nil
	}
	draft := s.draftViewLocked(p)
	count := 0
	for _, g := range draft.Groups {
		count += len(g.Cases)
	}
	if count > 0 {
		if err := s.validateDraftForPublishLocked(p, p.Current().TypeCode, draft.SubtaskMode, draft.Groups); err != nil {
			return EditorAcknowledgement{}, err
		}
	}
	r := cloneRevision(p.Current())
	r.ID = uuid.New()
	r.RevisionNo = p.nextRevisionNo()
	r.State = StateActive
	r.CreatedBy = actor
	r.CreatedAt = time.Now().UTC()
	r.PublishedAt = &r.CreatedAt
	r.Reason = reason
	r.Action = "publish"
	r.OperationID = uuid.New()
	_, reusable := s.testdata[r.TestdataID]
	if count > 0 && !reusable {
		data := s.publishedRevisionFromDraftLocked(p, r.ID, draft.SubtaskMode, draft.Groups)
		data.RevisionNo = r.RevisionNo
		data.CreatedBy = actor
		r.TestdataID = data.ID
		s.testdata[data.ID] = data
		s.problemTestData[p.ID] = append(s.problemTestData[p.ID], data.ID)
		p.draftHistory = append(p.draftHistory, storedDraft{TypeCode: r.TypeCode, SubtaskMode: draft.SubtaskMode, Groups: cloneDraftGroups(draft.Groups), Reason: reason, UpdatedAt: r.CreatedAt, UpdatedBy: actor})
	}
	if len(p.draftHistory) > 0 {
		s.draftComponents[r.TestdataID] = p.draftHistory[len(p.draftHistory)-1]
	}
	if _, err := s.commitRevisionLocked(actor, p, r); err != nil {
		return EditorAcknowledgement{}, err
	}
	return ack(p), nil
}

func (s *Service) EditorTestdata(actor uuid.UUID, slug string) (TestdataDraft, error) {
	if s.db != nil {
		var out TestdataDraft
		err := s.runDatabase(slug, actor, false, "EditorTestdata", "", func(next *Service) error { var err error; out, err = next.EditorTestdata(actor, slug); return err })
		return out, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return TestdataDraft{}, ErrNotFound
	}
	out := s.draftViewLocked(p)
	out.Version = p.Current().RevisionNo
	return out, nil
}

func (s *Service) databaseRevisionHistory(actor uuid.UUID, slug string) ([]Revision, error) {
	if !s.Can(actor, slug, PermissionEdit) {
		return nil, ErrNotFound
	}
	rows, err := s.db.Query(revisionSelect+` JOIN problem.problems p ON p.id=r.problem_id WHERE p.slug=$1 ORDER BY r.revision_no DESC`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Revision{}
	for rows.Next() {
		r, _, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
