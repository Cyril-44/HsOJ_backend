package problem

import (
	"database/sql"
	"testing"

	"github.com/google/uuid"
)

func statementProblem(locales []LocalizedContent) ProblemInput {
	return ProblemInput{Slug: "statement-test", Branches: locales, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144}
}

func TestBranchTitlesAreRequired(t *testing.T) {
	s := NewService()
	owner := uuid.New()
	for _, title := range []string{"", " \n\t", "\u00a0\u3000"} {
		if _, err := s.CreateProblem(owner, statementProblem([]LocalizedContent{
			{Branch: "zh-CN", Title: "Valid"}, {Branch: "en-US", Title: title},
		})); err != ErrInvalidInput {
			t.Fatalf("blank title accepted alongside a titled branch: %q %v", title, err)
		}
	}
	created, err := s.CreateProblem(owner, statementProblem([]LocalizedContent{
		{Branch: "zh-CN", Title: "  测试  ", Statement: "正文"},
		{Branch: "en-US", Title: "English", StatementMode: "markdown", Statement: "# Full statement"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := created.CurrentRevision.Branches; len(got) != 2 || got[0].Title != "测试" || got[0].StatementMode != "standard" {
		t.Fatalf("languages not normalized: %+v", got)
	}
	for _, title := range []string{"", " \n\t", "\u00a0\u3000"} {
		if _, err := putStatementBranch(s, owner, created.Slug, "en-US", LocalizedContent{Branch: "en-US", Title: title}, "empty title"); err != ErrInvalidInput {
			t.Fatalf("blank branch replacement accepted: %q %v", title, err)
		}
		branches := cloneBranches(created.CurrentRevision.Branches)
		branches[1].Title = title
		if _, err := s.UpdateProblem(owner, created.Slug, ProblemUpdate{Branches: &branches}); err != ErrInvalidInput {
			t.Fatalf("blank title accepted in full update: %q %v", title, err)
		}
	}
	current, err := s.Problem(owner, created.Slug)
	if err != nil || len(current.Revisions) != 1 || len(current.CurrentRevision.Branches) != 2 || current.CurrentRevision.Branches[1].Statement != "# Full statement" {
		t.Fatalf("rejected titles changed content or history: %+v %v", current, err)
	}
	removed, err := deleteStatementBranch(s, owner, created.Slug, "en-US", "remove branch")
	if err != nil || len(removed.CurrentRevision.Branches) != 1 {
		t.Fatalf("explicit branch removal: %v", err)
	}
	if _, err := deleteStatementBranch(s, owner, created.Slug, "zh-CN", "remove last branch"); err != ErrInvalidInput {
		t.Fatalf("last branch removed: %v", err)
	}
	restored, err := restoreStatement(s, owner, created.Slug, created.CurrentRevision.ID, "restore translation")
	if err != nil || len(restored.CurrentRevision.Branches) != 2 || restored.CurrentRevision.RevisionNo != 3 {
		t.Fatalf("translation history: %+v %v", restored, err)
	}
	empty := []LocalizedContent{}
	if _, err = s.UpdateProblem(owner, created.Slug, ProblemUpdate{Branches: &empty}); err != ErrInvalidInput {
		t.Fatalf("all-empty patch: %v", err)
	}
}

func TestStatementAssetsRequireExactProblemBinding(t *testing.T) {
	s := NewService()
	owner := uuid.New()
	owned := uuid.New()
	bindings := map[string]map[uuid.UUID]bool{}
	s.SetStatementAttachmentValidator(func(actor uuid.UUID, slug string, id uuid.UUID, allowOwned bool) error {
		if allowOwned && actor == owner && id == owned {
			return nil
		}
		if bindings[slug][id] {
			return nil
		}
		return ErrInvalidInput
	})
	s.SetStatementAttachmentBinder(func(_ *sql.Tx, actor, _ uuid.UUID, slug string, ids []uuid.UUID) error {
		if actor != owner {
			return ErrInvalidInput
		}
		if bindings[slug] == nil {
			bindings[slug] = map[uuid.UUID]bool{}
		}
		for _, id := range ids {
			if id != owned {
				return ErrInvalidInput
			}
			bindings[slug][id] = true
		}
		return nil
	})
	branches := []LocalizedContent{{Branch: "en-US", Title: "Asset", StatementMode: "markdown", Statement: "![asset](/assets/" + owned.String() + ")"}}
	created, err := s.CreateProblem(owner, statementProblem(branches))
	if err != nil {
		t.Fatalf("create with an owned staged asset: %v", err)
	}
	if !bindings[created.Slug][owned] {
		t.Fatal("create did not bind staged asset to its problem")
	}
	foreign := uuid.New()
	bad := cloneBranches(created.CurrentRevision.Branches)
	bad[0].Statement = "[asset](/assets/" + foreign.String() + ")"
	if _, err := s.UpdateProblem(owner, created.Slug, ProblemUpdate{Branches: &bad, Reason: "bad reference"}); err != ErrInvalidInput {
		t.Fatalf("unbound asset reference accepted: %v", err)
	}
	if ids, err := statementAttachmentIDs([]LocalizedContent{{Statement: "https://example.test/assets/" + owned.String()}}); err != nil || len(ids) != 0 {
		t.Fatalf("external URL path was treated as a local attachment: %v %v", ids, err)
	}
	for _, remote := range []string{
		"https://cdn.example.test/img?key=/assets/" + owned.String(),
		"//cdn.example.test/assets/" + owned.String(),
	} {
		if ids, err := statementAttachmentIDs([]LocalizedContent{{Statement: "![remote](" + remote + ")"}}); err != nil || len(ids) != 0 {
			t.Fatalf("remote image URL path was treated as a local attachment: %q %v %v", remote, ids, err)
		}
	}
	for _, text := range []string{"example /assets/logo.png", "(/assets/logo.png)", "path=/assets/foo", "src/assets/logo.png"} {
		ids, err := statementAttachmentIDs([]LocalizedContent{{Statement: text + "\n[diagram]: /assets/" + owned.String()}})
		if err != nil || len(ids) != 1 || ids[0] != owned {
			t.Fatalf("paths in prose affected attachments: %s, %v %v", text, ids, err)
		}
	}
	if _, err := statementAttachmentIDs([]LocalizedContent{{Statement: "![bad](/assets/not-a-uuid)"}}); err == nil {
		t.Fatal("malformed local reference accepted")
	}

	id := uuid.New()
	branches = []LocalizedContent{{
		InputSpec:   "![input spec](/assets/" + id.String() + ")",
		OutputSpec:  "[output](</assets/" + id.String() + ">)",
		Constraints: "![constraint](/assets/" + id.String() + ")",
		Samples:     []StatementSample{{Input: pointer("/assets/" + foreign.String()), Output: pointer("verbatim"), Explanation: "![sample explanation](/assets/" + id.String() + ")"}},
		Sections:    []StatementSection{{Type: "sample", Sample: &StatementSample{Input: pointer("raw"), Output: pointer("raw"), Explanation: "![custom explanation](/assets/" + id.String() + ")"}}},
	}}
	ids, err := statementAttachmentIDs(branches)
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("rendered Markdown references not collected/deduplicated: %v %v", ids, err)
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

func TestStatementHistoryIsDeeplyCopied(t *testing.T) {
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
	restarted := s
	restored, err := restoreStatement(restarted, owner, created.Slug, firstID, "restore original layout")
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
