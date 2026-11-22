package problem

import "github.com/google/uuid"

// publishDataset builds fixtures through the same whole-problem transaction as clients.
func publishDataset(s *Service, actor uuid.UUID, slug string, input datasetInput) (datasetResult, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return datasetResult{}, err
	}
	patch := EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: ProblemUpdate{Reason: input.Reason}, Testdata: &EditorTestdata{SubtaskMode: input.SubtaskMode, Groups: input.Groups}}
	if input.TypeCode != "" {
		patch.TypeCode = &input.TypeCode
	}
	saved, err := s.PatchEditor(actor, slug, patch)
	if err != nil {
		return datasetResult{}, err
	}
	_, err = s.PublishEditor(actor, slug, saved.SectionVersions, input.Reason)
	if err != nil {
		return datasetResult{}, err
	}
	data, err := s.SystemLatestPublishedTestData(slug)
	if err != nil {
		return datasetResult{}, err
	}
	draft, err := s.TestdataDraft(actor, slug)
	return datasetResult{Draft: draft, PublishedRevisionID: data.ID}, err
}

func saveDatasetDraft(s *Service, actor uuid.UUID, slug string, input datasetInput) (TestdataDraft, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return TestdataDraft{}, err
	}
	patch := EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: ProblemUpdate{Reason: input.Reason}, Testdata: &EditorTestdata{SubtaskMode: input.SubtaskMode, Groups: input.Groups}}
	if input.TypeCode != "" {
		patch.TypeCode = &input.TypeCode
	}
	if _, err := s.PatchEditor(actor, slug, patch); err != nil {
		return TestdataDraft{}, err
	}
	return s.TestdataDraft(actor, slug)
}
func publishStatement(s *Service, actor uuid.UUID, slug string, _ uuid.UUID, reason string) (ProblemDetail, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return ProblemDetail{}, err
	}
	if _, err := s.PublishEditor(actor, slug, editor.SectionVersions, reason); err != nil {
		return ProblemDetail{}, err
	}
	return s.Problem(actor, slug)
}

func grantProblem(s *Service, actor uuid.UUID, slug string, input GrantInput) ([]Grant, error) {
	acl, err := s.ACL(actor, slug)
	if err != nil {
		return nil, err
	}
	return s.BatchGrants(actor, slug, BatchGrantInput{ExpectedRevision: acl.RevisionNo, Subjects: []GrantSubject{{Kind: input.Subject, ID: input.SubjectID}}, TeamRoles: input.TeamRoles, Permissions: []Permission{input.Permission}, Effect: string(input.Effect), ExpiresAt: input.ExpiresAt, Reason: input.Reason})
}
func restoreStatement(s *Service, actor uuid.UUID, slug string, id uuid.UUID, reason string) (ProblemDetail, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return ProblemDetail{}, err
	}
	if _, err := s.RestoreEditor(actor, slug, id, editor.Version, nil, reason); err != nil {
		return ProblemDetail{}, err
	}
	return s.Problem(actor, slug)
}
func putStatementBranch(s *Service, actor uuid.UUID, slug, branch string, content LocalizedContent, reason string) (ProblemDetail, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return ProblemDetail{}, err
	}
	branches := append([]LocalizedContent{}, editor.CurrentRevision.Branches...)
	content.Branch = branch
	found := false
	for i, b := range branches {
		if b.Branch == branch {
			branches[i] = content
			found = true
			break
		}
	}
	if !found {
		branches = append(branches, content)
	}
	if _, err := s.PatchEditor(actor, slug, EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: reason}}); err != nil {
		return ProblemDetail{}, err
	}
	return s.Problem(actor, slug)
}
func deleteStatementBranch(s *Service, actor uuid.UUID, slug, branch, reason string) (ProblemDetail, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return ProblemDetail{}, err
	}
	branches := []LocalizedContent{}
	for _, b := range editor.CurrentRevision.Branches {
		if b.Branch != branch {
			branches = append(branches, b)
		}
	}
	if _, err := s.PatchEditor(actor, slug, EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: reason}}); err != nil {
		return ProblemDetail{}, err
	}
	return s.Problem(actor, slug)
}

type datasetInput struct {
	ExpectedVersion int
	TypeCode        string
	SubtaskMode     bool
	Groups          []DraftGroup
	Reason          string
}
type datasetResult struct {
	Draft               TestdataDraft
	PublishedRevisionID uuid.UUID
}
