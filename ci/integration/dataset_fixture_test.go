package integration

import (
	"github.com/google/uuid"
	"hsoj/internal/problem"
)

// publishDataset builds fixtures through the same whole-problem transaction as clients.
func publishDataset(s *problem.Service, actor uuid.UUID, slug string, input datasetInput) (datasetResult, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return datasetResult{}, err
	}
	patch := problem.EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: problem.ProblemUpdate{Reason: input.Reason}, Testdata: &problem.EditorTestdata{SubtaskMode: input.SubtaskMode, Groups: input.Groups}}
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

func saveDatasetDraft(s *problem.Service, actor uuid.UUID, slug string, input datasetInput) (problem.TestdataDraft, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return problem.TestdataDraft{}, err
	}
	patch := problem.EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: problem.ProblemUpdate{Reason: input.Reason}, Testdata: &problem.EditorTestdata{SubtaskMode: input.SubtaskMode, Groups: input.Groups}}
	if input.TypeCode != "" {
		patch.TypeCode = &input.TypeCode
	}
	if _, err := s.PatchEditor(actor, slug, patch); err != nil {
		return problem.TestdataDraft{}, err
	}
	return s.TestdataDraft(actor, slug)
}
func publishStatement(s *problem.Service, actor uuid.UUID, slug string, _ uuid.UUID, reason string) (problem.ProblemDetail, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return problem.ProblemDetail{}, err
	}
	if _, err := s.PublishEditor(actor, slug, editor.SectionVersions, reason); err != nil {
		return problem.ProblemDetail{}, err
	}
	return s.Problem(actor, slug)
}

func grantProblem(s *problem.Service, actor uuid.UUID, slug string, input problem.GrantInput) ([]problem.Grant, error) {
	acl, err := s.ACL(actor, slug)
	if err != nil {
		return nil, err
	}
	return s.BatchGrants(actor, slug, problem.BatchGrantInput{ExpectedRevision: acl.RevisionNo, Subjects: []problem.GrantSubject{{Kind: input.Subject, ID: input.SubjectID}}, TeamRoles: input.TeamRoles, Permissions: []problem.Permission{input.Permission}, Effect: string(input.Effect), ExpiresAt: input.ExpiresAt, Reason: input.Reason})
}
func restoreStatement(s *problem.Service, actor uuid.UUID, slug string, id uuid.UUID, reason string) (problem.ProblemDetail, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return problem.ProblemDetail{}, err
	}
	if _, err := s.RestoreEditor(actor, slug, id, editor.Version, nil, reason); err != nil {
		return problem.ProblemDetail{}, err
	}
	return s.Problem(actor, slug)
}
func putStatementBranch(s *problem.Service, actor uuid.UUID, slug, branch string, content problem.LocalizedContent, reason string) (problem.ProblemDetail, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return problem.ProblemDetail{}, err
	}
	branches := append([]problem.LocalizedContent{}, editor.CurrentRevision.Branches...)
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
	if _, err := s.PatchEditor(actor, slug, problem.EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: problem.ProblemUpdate{Branches: &branches, Reason: reason}}); err != nil {
		return problem.ProblemDetail{}, err
	}
	return s.Problem(actor, slug)
}
func deleteStatementBranch(s *problem.Service, actor uuid.UUID, slug, branch, reason string) (problem.ProblemDetail, error) {
	editor, err := s.Editor(actor, slug)
	if err != nil {
		return problem.ProblemDetail{}, err
	}
	branches := []problem.LocalizedContent{}
	for _, b := range editor.CurrentRevision.Branches {
		if b.Branch != branch {
			branches = append(branches, b)
		}
	}
	if _, err := s.PatchEditor(actor, slug, problem.EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: problem.ProblemUpdate{Branches: &branches, Reason: reason}}); err != nil {
		return problem.ProblemDetail{}, err
	}
	return s.Problem(actor, slug)
}

type datasetInput struct {
	ExpectedVersion int
	TypeCode        string
	SubtaskMode     bool
	Groups          []problem.DraftGroup
	Reason          string
}
type datasetResult struct {
	Draft               problem.TestdataDraft
	PublishedRevisionID uuid.UUID
}
