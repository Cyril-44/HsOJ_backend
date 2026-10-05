package problem

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

func statementProblem(locales []LocalizedContent) ProblemInput {
	return ProblemInput{Slug: "statement-test", Branches: locales, TypeCode: "traditional", Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144}
}

func TestEmptyTitlesDisableTranslations(t *testing.T) {
	s := NewService()
	owner := uuid.New()
	created, err := s.CreateProblem(owner, statementProblem([]LocalizedContent{
		{Branch: "zh-CN", Title: "  测试  ", Statement: "正文"},
		{Branch: "en-US", Title: " \n\t", StatementMode: "invalid-unused-mode"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := created.CurrentRevision.Branches; len(got) != 1 || got[0].Title != "测试" || got[0].StatementMode != "standard" {
		t.Fatalf("languages not normalized: %+v", got)
	}
	added, err := s.PutBranch(owner, created.Slug, "en-US", LocalizedContent{Branch: "en-US", Title: "English", StatementMode: "markdown", Statement: "# Full statement"}, "")
	if err != nil || len(added.CurrentRevision.Branches) != 2 {
		t.Fatalf("enable translation: %v", err)
	}
	disabled, err := s.PutBranch(owner, created.Slug, "en-US", LocalizedContent{Branch: "en-US", Title: ""}, "disable")
	if err != nil || len(disabled.CurrentRevision.Branches) != 1 {
		t.Fatalf("disable translation: %v", err)
	}
	if _, err = s.PutBranch(owner, created.Slug, "zh-CN", LocalizedContent{Branch: "zh-CN", Title: " "}, ""); err != ErrInvalidInput {
		t.Fatalf("last translation removed: %v", err)
	}
	restored, err := s.RestoreRevision(owner, created.Slug, added.CurrentRevision.ID, "restore translation")
	if err != nil || len(restored.CurrentRevision.Branches) != 2 || restored.CurrentRevision.RevisionNo != 4 {
		t.Fatalf("translation history: %+v %v", restored, err)
	}
	empty := []LocalizedContent{{Branch: "en-US"}}
	if _, err = s.UpdateProblem(owner, created.Slug, ProblemUpdate{Branches: &empty}); err != ErrInvalidInput {
		t.Fatalf("all-empty patch: %v", err)
	}
}

func TestStatementModesAndValidation(t *testing.T) {
	pdf := uuid.New()
	modes := []LocalizedContent{
		{Branch: "zh-CN", Title: "标准", StatementMode: "standard", Statement: "描述", InputSpec: "输入", OutputSpec: "输出", Samples: []StatementSample{
			{Input: pointer("1\n"), Output: pointer("2\n"), Explanation: "**解释**"},
			{Input: pointer(""), Output: pointer("")},
		}, Constraints: "1 ≤ n ≤ 100"},
		{Branch: "zh-CN", Title: "Markdown", StatementMode: "markdown", Statement: "# 所有内容\n\n```\n1\n```"},
		{Branch: "zh-CN", Title: "PDF", StatementMode: "pdf", PDFFileID: &pdf},
		{Branch: "zh-CN", Title: "自定义", StatementMode: "custom", Sections: []StatementSection{
			{Type: "markdown", Title: "背景", Markdown: "before"},
			{Type: "pdf", Title: "题面", PDFFileID: &pdf},
			{Type: "sample", Title: "样例 1", Sample: &StatementSample{Input: pointer("a\n"), Output: pointer("b\n"), Explanation: "解释"}},
			{Type: "markdown", Title: "约定", Markdown: "after"},
		}},
	}
	for _, content := range modes {
		t.Run(content.StatementMode, func(t *testing.T) {
			s := NewService()
			s.SetStatementPDFValidator(func(id uuid.UUID) error {
				if id != pdf {
					return ErrInvalidInput
				}
				return nil
			})
			created, err := s.CreateProblem(uuid.New(), statementProblem([]LocalizedContent{content}))
			if err != nil {
				t.Fatal(err)
			}
			got := created.CurrentRevision.Branches[0]
			if got.StatementMode != content.StatementMode || len(got.Sections) != len(content.Sections) || len(got.Samples) != len(content.Samples) {
				t.Fatalf("mode lost: %+v", got)
			}
			if got.StatementMode == "custom" && (got.Sections[0].Title != "背景" || got.Sections[3].Markdown != "after") {
				t.Fatal("section order lost")
			}
		})
	}
	for _, bad := range []LocalizedContent{
		{StatementMode: "other"}, {StatementMode: "pdf"}, {StatementMode: "pdf", PDFFileID: pointer(uuid.Nil)},
		{StatementMode: "standard", PDFFileID: &pdf}, {StatementMode: "markdown", InputSpec: "wrong"},
		{StatementMode: "pdf", PDFFileID: &pdf, Statement: "wrong"}, {StatementMode: "custom"},
		{StatementMode: "standard", Samples: []StatementSample{{Input: pointer("input")}}},
		{StatementMode: "custom", Sections: []StatementSection{{Type: "html"}}},
		{StatementMode: "custom", Sections: []StatementSection{{Type: "sample"}}},
		{StatementMode: "custom", Sections: []StatementSection{{Type: "pdf", PDFFileID: &pdf, Markdown: "wrong"}}},
		{StatementMode: "custom", Sections: []StatementSection{{Type: "markdown", PDFFileID: &pdf}}},
	} {
		bad.Branch = "en-US"
		bad.Title = "Invalid"
		if _, err := NewService().CreateProblem(uuid.New(), statementProblem([]LocalizedContent{bad})); err != ErrInvalidInput {
			t.Fatalf("invalid content accepted: %+v (%v)", bad, err)
		}
	}
	duplicate := []LocalizedContent{{Branch: "en-US", Title: "one"}, {Branch: "en-US", Title: "two"}}
	if _, err := NewService().CreateProblem(uuid.New(), statementProblem(duplicate)); err != ErrInvalidInput {
		t.Fatal("duplicate language accepted")
	}
}

func TestStatementHistoryAndCheckpointAreDeepCopies(t *testing.T) {
	s := NewService()
	owner := uuid.New()
	pdf := uuid.New()
	original := []LocalizedContent{{Branch: "en-US", Title: "Ordered", StatementMode: "custom", Sections: []StatementSection{
		{Type: "markdown", Title: "Background", Markdown: "before"},
		{Type: "sample", Sample: &StatementSample{Input: pointer("1\n"), Output: pointer("2\n"), Explanation: "sample"}},
		{Type: "pdf", PDFFileID: &pdf},
	}}}
	created, err := s.CreateProblem(owner, statementProblem(original))
	if err != nil {
		t.Fatal(err)
	}
	firstID := created.CurrentRevision.ID
	*original[0].Sections[1].Sample.Input = "caller edit"
	*created.CurrentRevision.Branches[0].Sections[1].Sample.Output = "response edit"
	*created.Revisions[0].Branches[0].Sections[2].PDFFileID = uuid.Nil
	current, _ := s.Problem(owner, created.Slug)
	if *current.CurrentRevision.Branches[0].Sections[1].Sample.Input != "1\n" || *current.CurrentRevision.Branches[0].Sections[1].Sample.Output != "2\n" || *current.CurrentRevision.Branches[0].Sections[2].PDFFileID != pdf {
		t.Fatal("history aliases input/output data")
	}
	reordered := cloneBranches(current.CurrentRevision.Branches)
	reordered[0].Sections = append([]StatementSection{{Type: "markdown", Title: "Prologue", Markdown: "new top"}}, reordered[0].Sections...)
	reordered[0].Sections = append(reordered[0].Sections, StatementSection{Type: "markdown", Title: "Notes", Markdown: "new bottom"})
	_, err = s.UpdateProblem(owner, created.Slug, ProblemUpdate{Branches: &reordered})
	if err != nil {
		t.Fatal(err)
	}
	*reordered[0].Sections[2].Sample.Input = "late edit"
	checkpoint := &store.MemStore{}
	if records := s.TakeDirtyEntities(); len(records) == 0 {
		t.Fatal("no dirty entities to checkpoint")
	} else if err := checkpoint.SaveEntities(context.Background(), "problem", records); err != nil {
		t.Fatal(err)
	}
	restarted := NewService()
	rows, err := checkpoint.LoadEntities(context.Background(), "problem")
	if err != nil || len(rows) == 0 {
		t.Fatalf("load entities: %v (%d rows)", err, len(rows))
	}
	for _, row := range rows {
		if err := restarted.RestoreEntity(row.Type, row.ID, row.Raw); err != nil {
			t.Fatalf("restore %s/%s: %v", row.Type, row.ID, err)
		}
	}
	if err := restarted.RestoreFinalize(); err != nil {
		t.Fatal(err)
	}
	restored, err := restarted.RestoreRevision(owner, created.Slug, firstID, "restore original layout")
	if err != nil {
		t.Fatal(err)
	}
	sections := restored.CurrentRevision.Branches[0].Sections
	if restored.CurrentRevision.RevisionNo != 3 || len(sections) != 3 || sections[0].Title != "Background" || *sections[1].Sample.Input != "1\n" || *sections[2].PDFFileID != pdf {
		t.Fatalf("restore lost content/order: %+v", sections)
	}
	revisions, err := restarted.Revisions(owner, created.Slug)
	if err != nil || len(revisions) != 3 || len(revisions[1].Branches[0].Sections) != 5 {
		t.Fatalf("revision history changed: %v", err)
	}
}
