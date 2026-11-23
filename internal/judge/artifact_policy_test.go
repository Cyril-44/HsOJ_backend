package judge

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func TestArtifactDownloadDecisionIdentifiesArtifactsAndOrdinaryFiles(t *testing.T) {
	s, _, _, owner, _, _, objects := newJudgeFixture(t)
	ordinary, err := objects.Put(context.Background(), owner, "", "ordinary", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	ordinaryID := uuid.MustParse(ordinary.ID)
	if recognized, allowed, bypassOwner, err := s.ArtifactDownloadDecision(owner, ordinaryID); err != nil || recognized || allowed || bypassOwner {
		t.Fatalf("ordinary file classification: recognized=%v allowed=%v bypassOwner=%v err=%v", recognized, allowed, bypassOwner, err)
	}

	view, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := objects.Put(context.Background(), owner, "", "protected judge output", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	artifactID := uuid.MustParse(artifact.ID)
	s.mu.Lock()
	s.artifacts[artifactID] = storedArtifact{SubmissionID: view.ID}
	stored := s.items[view.ID]
	stored.revisions[0].CaseResults = []CaseRecord{{CaseID: "1", Artifacts: &Artifacts{Output: &Artifact{FileID: artifactID}}}}
	s.mu.Unlock()
	if recognized, allowed, bypassOwner, err := s.ArtifactDownloadDecision(owner, artifactID); err != nil || !recognized || !allowed || bypassOwner {
		t.Fatalf("non-contest artifact classification: recognized=%v allowed=%v bypassOwner=%v err=%v", recognized, allowed, bypassOwner, err)
	}

	metadata := &TemporaryInput{TypeCode: "traditional", SourceFileID: artifactID, Files: []TemporaryFile{
		{Name: "main.py", FileID: artifactID},
		{Name: "one.in", FileID: ordinaryID},
		{Name: "one.out", FileID: ordinaryID},
	}}
	if _, _, _, _, err := s.temporaryInputs(context.Background(), owner, metadata, "python/3"); err != ErrInvalidSubmission {
		t.Fatalf("remembered judge artifact accepted as temporary source/data: %v", err)
	}
}
