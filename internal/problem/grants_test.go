package problem

import (
	"testing"

	"github.com/google/uuid"
)

type grantIdentities struct{ admin, member, team uuid.UUID }

func (d grantIdentities) IsAdmin(id uuid.UUID) bool { return id == d.admin }
func (d grantIdentities) TeamIDsForUser(id uuid.UUID) []uuid.UUID {
	if id == d.member {
		return []uuid.UUID{d.team}
	}
	return nil
}

func TestInteractionSettingSurvivesDraftAndPublication(t *testing.T) {
	s := NewService()
	owner := uuid.New()
	p, err := s.CreateProblem(owner, ProblemInput{Slug: "recording-draft", TypeCode: "interactive", TypeConfig: map[string]any{"interactor": map[string]any{"text": "int main() {}"}}, Branches: []LocalizedContent{{Branch: "en", Title: "Record"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	input := datasetInput{TypeCode: "interactive", Groups: []DraftGroup{{Name: "all", Score: 100, ScoringType: "sum", Cases: []DraftCase{{Type: "interactive", Config: map[string]any{"recordInteraction": false}}}}}, Reason: "configure recording"}
	saved, err := saveDatasetDraft(s, owner, p.Slug, input)
	if err != nil || saved.Groups[0].Cases[0].Config["recordInteraction"] != false {
		t.Fatalf("draft=%+v err=%v", saved, err)
	}
	saved.Groups[0].Cases[0].Config["recordInteraction"] = true
	read, err := s.TestdataDraft(owner, p.Slug)
	if err != nil || read.Groups[0].Cases[0].Config["recordInteraction"] != false {
		t.Fatal("response mutation rewrote immutable draft")
	}
	input.ExpectedVersion = 1
	published, err := publishDataset(s, owner, p.Slug, input)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := s.TestDataRevision(owner, p.Slug, published.PublishedRevisionID.String())
	if err != nil || revision.Groups[0].Cases[0].Config["recordInteraction"] != false {
		t.Fatalf("published=%+v err=%v", revision, err)
	}
	input.ExpectedVersion = 2
	input.Groups[0].Cases[0].Config["recordInteraction"] = "false"
	if _, err := saveDatasetDraft(s, owner, p.Slug, input); err == nil {
		t.Fatal("non-boolean recording setting accepted")
	}
}
