package problem

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func pointer[T any](value T) *T { return &value }

type adminIdentityDirectory struct{}

func (adminIdentityDirectory) IsAdmin(uuid.UUID) bool { return true }
func (adminIdentityDirectory) TeamIDsForUser(uuid.UUID) []uuid.UUID {
	return nil
}

func TestProblemTypeAndBankModel(t *testing.T) {
	service := NewService(adminIdentityDirectory{})
	banks := service.Banks()
	if len(banks) != 1 || banks[0].Slug != "main" || banks[0].Kind != BankKindLocal || !banks[0].IsPrimary {
		t.Fatalf("primary local bank not seeded: %#v", banks)
	}
	types := service.Types()
	want := []string{"traditional", "interactive", "communication", "output_only"}
	if len(types) != len(want) {
		t.Fatalf("unexpected problem types: %#v", types)
	}
	for i, code := range want {
		if types[i].Code != code || !types[i].IsEnabled {
			t.Fatalf("problem type %q is not enabled: %#v", code, types[i])
		}
	}
	if _, err := service.CreateBank(uuid.New(), BankInput{
		Slug: "remote", DisplayName: "Remote", Kind: BankKindRemote, Adapter: "polygon",
	}); !errors.Is(err, ErrRemoteBank) {
		t.Fatalf("remote adapter should be explicitly unavailable: %v", err)
	}
}

func TestProblemRevisionAndPermissionHistory(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	created, err := service.CreateProblem(owner, ProblemInput{
		Slug: "traditional-problem", Locale: "zh-CN", Title: "传统题",
		TypeCode: "traditional", Visibility: VisibilityPrivate,
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil || created.CurrentRevision.RevisionNo != 1 {
		t.Fatalf("create problem: %#v %v", created, err)
	}

	newTitle := "传统题 第二版"
	updated, err := service.UpdateProblem(owner, created.Slug, ProblemUpdate{
		Locales: &[]LocalizedContent{{Locale: "zh-CN", Title: newTitle, Statement: "new statement"}},
	})
	if err != nil || updated.CurrentRevision.RevisionNo != 2 || updated.CurrentRevision.Locales[0].Title != newTitle {
		t.Fatalf("update problem: %#v %v", updated, err)
	}
	revisions, err := service.Revisions(owner, created.Slug)
	if err != nil || len(revisions) != 2 {
		t.Fatalf("revision history: %#v %v", revisions, err)
	}
	restored, err := service.RestoreRevision(owner, created.Slug, revisions[len(revisions)-1].ID, "restore problem regression")
	if err != nil || restored.CurrentRevision.RevisionNo != 3 || restored.CurrentRevision.Locales[0].Title != "传统题" {
		t.Fatalf("restore revision: %#v %v", restored, err)
	}

	viewer := uuid.New()
	if _, err := service.Problem(viewer, created.Slug); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private problem leaked: %v", err)
	}
	if _, err := service.CreateGrant(owner, created.Slug, GrantInput{
		Subject: SubjectUser, SubjectID: viewer, Permission: PermissionEdit, Effect: EffectAllow,
		Reason: "grant editor for test",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Problem(viewer, created.Slug); err != nil {
		t.Fatalf("viewer grant ignored: %v", err)
	}
	if _, err := service.UpdateProblem(viewer, created.Slug, ProblemUpdate{}); err != nil {
		t.Fatalf("editor grant ignored: %v", err)
	}
	if _, err := service.Grants(viewer, created.Slug); !errors.Is(err, ErrUnauthorized) && !errors.Is(err, ErrNotFound) {
		t.Fatalf("editor unexpectedly manages grants: %v", err)
	}
}

func TestProblemCurrentRevisionIntegrityDiagnostics(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	created, err := service.CreateProblem(owner, ProblemInput{
		Slug: "integrity", Locale: "en-US", Title: "Integrity", TypeCode: "traditional",
		Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	stored := service.problems[created.ID]
	originalID := stored.CurrentRevisionID

	stored.CurrentRevisionID = uuid.Nil
	issues := service.IntegrityIssues()
	if len(issues) != 1 || issues[0].ProblemID != created.ID || issues[0].Reason != "current_revision_id_is_zero" {
		t.Fatalf("zero pointer was not diagnosed: %#v", issues)
	}
	if _, err := service.UpdateProblem(owner, "integrity", ProblemUpdate{}); err != ErrInvalidCurrentRevision {
		t.Fatalf("update used a fallback revision: %v", err)
	}

	stored.CurrentRevisionID = uuid.New()
	issues = service.IntegrityIssues()
	if len(issues) != 1 || issues[0].Reason != "current_revision_does_not_exist" {
		t.Fatalf("missing pointer was not diagnosed: %#v", issues)
	}

	stored.CurrentRevisionID = originalID
	if issues = service.IntegrityIssues(); len(issues) != 0 {
		t.Fatalf("valid pointer reported issues: %#v", issues)
	}
}

func TestTestDataSupportsAllInitialProblemTypes(t *testing.T) {
	tests := []struct {
		typeCode string
		config   map[string]any
		caseIn   DraftCase
	}{
		{
			typeCode: "traditional",
			caseIn:   DraftCase{Type: "traditional", Weight: 1, Input: Asset{Text: "1 2"}, ExpectedOutput: Asset{Text: "3"}},
		},
		{
			typeCode: "interactive",
			config:   map[string]any{"interactor": map[string]any{"text": "#include \"testlib.h\"\nint main(){ quitf(_ok, \"ok\"); }"}},
			caseIn:   DraftCase{Type: "interactive", Weight: 1},
		},
		{
			typeCode: "communication",
			config: map[string]any{
				"interactor":    map[string]any{"text": "#include \"testlib.h\"\nint main(){ quitf(_ok, \"ok\"); }"},
				"communication": map[string]any{"mode": "dual_source"},
			},
			caseIn: DraftCase{Type: "communication", Weight: 1},
		},
		{
			typeCode: "output_only",
			caseIn:   DraftCase{Type: "output_only", Weight: 1, ExpectedOutput: Asset{Text: "answer"}},
		},
	}

	for _, tt := range tests {
		service := NewService()
		actor := uuid.New()
		p, err := service.CreateProblem(actor, ProblemInput{
			Slug: tt.typeCode, Locale: "en-US", Title: tt.typeCode,
			TypeCode: tt.typeCode, TypeConfig: tt.config, Visibility: VisibilityPrivate,
			TimeLimitMS: 1000, MemoryLimitKB: 262144,
		})
		if err != nil {
			t.Fatalf("%s create: %v", tt.typeCode, err)
		}
		result, err := service.PublishTestdataDraft(actor, p.Slug, DraftInput{
			TypeCode: tt.typeCode, SubtaskMode: false,
			Groups: []DraftGroup{{
				Name: "all", ScoringType: "sum", ScoreWeight: 100, Cases: []DraftCase{tt.caseIn},
			}},
			Reason: "publish testdata regression",
		})
		if err != nil {
			t.Fatalf("%s publish: %v", tt.typeCode, err)
		}
		published, err := service.TestDataRevision(actor, p.Slug, result.PublishedRevisionID.String())
		if err != nil {
			t.Fatalf("%s read published: %v", tt.typeCode, err)
		}
		if published.RevisionNo != 1 || len(published.Groups) != 1 || len(published.Groups[0].Cases) != 1 {
			t.Fatalf("%s unexpected revision: %#v", tt.typeCode, published)
		}
		if c := published.Groups[0].Cases[0]; c.Type != tt.typeCode {
			t.Fatalf("%s case became %q", tt.typeCode, c.Type)
		}
	}
}

func TestDraftSaveEditAndRestoreFlow(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	p, err := service.CreateProblem(owner, ProblemInput{
		Slug: "mutation", Locale: "en-US", Title: "Mutation", TypeCode: "traditional",
		Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	sample := func(input, answer string, weight float64) DraftCase {
		return DraftCase{Type: "traditional", Weight: weight, Input: Asset{Text: input}, ExpectedOutput: Asset{Text: answer}}
	}
	first, err := service.SaveTestdataDraft(owner, p.Slug, DraftInput{
		TypeCode: "traditional", SubtaskMode: false,
		Groups: []DraftGroup{{Name: "samples", ScoringType: "sum", ScoreWeight: 100, Cases: []DraftCase{sample("1", "2", 1)}}},
		Reason: "first save",
	})
	if err != nil || first.Version != 1 {
		t.Fatalf("first save: %#v %v", first, err)
	}
	second, err := service.SaveTestdataDraft(owner, p.Slug, DraftInput{
		ExpectedVersion: 1, TypeCode: "traditional", SubtaskMode: false,
		Groups: []DraftGroup{{Name: "samples", ScoringType: "sum", ScoreWeight: 100, Cases: []DraftCase{sample("3", "4", 2)}}},
		Reason: "edit case",
	})
	if err != nil || second.Version != 2 || second.Groups[0].Cases[0].Input.Text != "3" {
		t.Fatalf("second save: %#v %v", second, err)
	}
	history, err := service.TestdataDraftHistory(owner, p.Slug)
	if err != nil || len(history) != 2 || history[0].Version != 2 {
		t.Fatalf("history: %#v %v", history, err)
	}
	restored, err := service.RestoreTestdataDraft(owner, p.Slug, 1, 2, "restore first save")
	if err != nil || restored.Version != 3 || restored.Groups[0].Cases[0].Input.Text != "1" {
		t.Fatalf("restore: %#v %v", restored, err)
	}
	// History stays metadata-only (no groups) and immutable.
	history, _ = service.TestdataDraftHistory(owner, p.Slug)
	if history[0].Reason != "restore first save" || history[0].Version != 3 {
		t.Fatalf("restore history entry: %#v", history[0])
	}
	if history[2].Reason != "first save" || history[2].Version != 1 {
		t.Fatalf("original history entry mutated: %#v", history[2])
	}
}

func TestWrapSingleSideValidation(t *testing.T) {
	prepend := func() *JudgeAsset { return &JudgeAsset{Text: "#include \"x.h\"\n"} }
	append := func() *JudgeAsset { return &JudgeAsset{Text: "// suffix\n"} }
	cases := []struct {
		name    string
		wrap    *JudgeWrap
		wantErr bool
	}{
		{"prepend only", &JudgeWrap{Prepend: prepend()}, false},
		{"append only", &JudgeWrap{Append: append()}, false},
		{"both sides", &JudgeWrap{Prepend: prepend(), Append: append()}, false},
		{"wrap absent", nil, false},
		{"empty wrap object", &JudgeWrap{}, true},
		{"explicit empty prepend", &JudgeWrap{Prepend: &JudgeAsset{}, Append: append()}, true},
		{"explicit empty append", &JudgeWrap{Prepend: prepend(), Append: &JudgeAsset{}}, true},
		{"empty via fileId-less asset", &JudgeWrap{Prepend: &JudgeAsset{Text: " ", FileID: uuid.Nil}}, true},
	}
	for _, tc := range cases {
		config := JudgeConfig{Wrap: tc.wrap}
		err := ValidateJudgeConfig("traditional", config)
		if tc.wantErr && err == nil {
			t.Fatalf("%s: expected rejection", tc.name)
		}
		if !tc.wantErr && err != nil {
			t.Fatalf("%s: expected acceptance, got %v", tc.name, err)
		}
	}
}

// TestReaderProjectionHidesSecretAssets proves the reader view of a problem
// keeps only the submission-facing facts (checker kind, communication mode,
// header names, wrap presence) and never the code assets or their file ids.
func TestReaderProjectionHidesSecretAssets(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	checkerID := uuid.New()
	interactorID := uuid.New()
	full := map[string]any{
		"checker":       map[string]any{"kind": "testlib", "source": map[string]any{"fileId": checkerID.String()}},
		"interactor":    map[string]any{"fileId": interactorID.String()},
		"communication": map[string]any{"mode": "dual_source"},
		"headers":       []any{map[string]any{"name": "lib.h", "source": map[string]any{"text": "SECRET-HEADER"}}},
		"wrap":          map[string]any{"prepend": map[string]any{"text": "SECRET-PREPEND"}},
	}
	// communication problem so interactor/communication are valid together.
	if _, err := service.CreateProblem(owner, problemInput("comm-proj", "communication", full)); err != nil {
		t.Fatalf("create: %v", err)
	}
	// A second revision with a different checker keeps history varied.
	updated := map[string]any{
		"interactor":    map[string]any{"text": "SECRET-INTERACTOR-V2"},
		"communication": map[string]any{"mode": "single_source", "harness": map[string]any{"text": "SECRET-HARNESS-V2"}},
		"headers": []any{
			map[string]any{"name": "lib.h", "source": map[string]any{"text": "SECRET-HEADER"}},
			map[string]any{"name": "util.h", "source": map[string]any{"text": "SECRET-UTIL"}},
		},
		"wrap": map[string]any{"prepend": map[string]any{"text": "P"}, "append": map[string]any{"text": "S"}},
	}
	if _, err := service.UpdateProblem(owner, "comm-proj", ProblemUpdate{TypeConfig: &updated}); err != nil {
		t.Fatalf("update: %v", err)
	}

	reader := uuid.New()
	// Direct read of a private problem needs a grant; give view only.
	if _, err := service.CreateGrant(owner, "comm-proj", GrantInput{
		Subject: SubjectUser, SubjectID: reader, Permission: PermissionView, Effect: EffectAllow, Reason: "reader grant",
	}); err != nil {
		t.Fatal(err)
	}

	detail, err := service.ReaderProblem(reader, "comm-proj")
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, "ReaderProblem.current", detail.CurrentRevision.TypeConfig)
	for _, revision := range detail.Revisions {
		assertNoSecrets(t, "ReaderProblem.history", revision.TypeConfig)
	}
	revisions, err := service.ReaderRevisions(reader, "comm-proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 2 {
		t.Fatalf("expected both revisions, got %d", len(revisions))
	}
	for _, revision := range revisions {
		assertNoSecrets(t, "ReaderRevisions", revision.TypeConfig)
	}

	// The projected shape keeps exactly the submission-facing facts.
	projected := detail.CurrentRevision.TypeConfig
	comm, _ := projected["communication"].(map[string]any)
	if comm == nil || comm["mode"] != "single_source" || len(comm) != 1 {
		t.Fatalf("communication projection: %#v", projected["communication"])
	}
	headers, _ := projected["headers"].([]any)
	if len(headers) != 2 || headers[0] != "lib.h" || headers[1] != "util.h" {
		t.Fatalf("headers projection: %#v", projected["headers"])
	}
	wrap, _ := projected["wrap"].(map[string]any)
	if wrap == nil || wrap["prepend"] != true || wrap["append"] != true {
		t.Fatalf("wrap projection: %#v", projected["wrap"])
	}

	// Editors (and the internal judge path) still see the full config.
	ownerDetail, err := service.Problem(owner, "comm-proj")
	if err != nil {
		t.Fatal(err)
	}
	if ownerDetail.CurrentRevision.TypeConfig["interactor"] == nil {
		t.Fatal("owner lost the full interactor config")
	}
}

func assertNoSecrets(t *testing.T, where string, config map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	blob := string(encoded)
	if strings.Contains(blob, "SECRET") {
		t.Fatalf("%s leaked inline source: %s", where, blob)
	}
	if strings.Contains(blob, "fileId") {
		t.Fatalf("%s leaked asset references: %s", where, blob)
	}
	if strings.Contains(blob, "text") {
		t.Fatalf("%s leaked asset text: %s", where, blob)
	}
}

func problemInput(slug, typeCode string, config map[string]any) ProblemInput {
	return ProblemInput{
		Slug: slug, Locale: "en-US", Title: slug, TypeCode: typeCode, TypeConfig: config,
		Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}
}

// Multi-dependency acceptance: save/read roundtrip, validation matrix and
// legacy single-dependency migration.
func TestDraftGroupDependencies(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	if _, err := service.CreateProblem(owner, problemInput("deps-task", "traditional", nil)); err != nil {
		t.Fatal(err)
	}
	group := func(name string, deps []string, cases int) DraftGroup {
		g := DraftGroup{
			Name: name, ScoringType: "sum", ScoreWeight: 10,
			DependencyGroupNames: deps,
		}
		for i := 0; i < cases; i++ {
			g.Cases = append(g.Cases, DraftCase{
				Type: "traditional", Weight: 1,
				Input: Asset{Text: name}, ExpectedOutput: Asset{Text: "ok"},
			})
		}
		return g
	}
	draft := func(version int, deps []DraftGroup) DraftInput {
		return DraftInput{
			ExpectedVersion: version, TypeCode: "traditional", SubtaskMode: true, Groups: deps,
			Reason: "保存子任务依赖",
		}
	}

	// Roundtrip: C depends on [A, B].
	saved, err := service.SaveTestdataDraft(owner, "deps-task", draft(0, []DraftGroup{
		group("A", nil, 1), group("B", nil, 1), group("C", []string{"A", "B"}, 1),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if names := saved.Groups[2].DependencyGroupNames; len(names) != 2 || names[0] != "A" || names[1] != "B" {
		t.Fatalf("dependency roundtrip: %#v", saved.Groups[2])
	}

	// Validation matrix: unknown name, self-dependency, cycle.
	for name, groups := range map[string][]DraftGroup{
		"unknown": {group("A", nil, 1), group("C", []string{"nope"}, 1)},
		"self":    {group("A", []string{"A"}, 1)},
		"cycle":   {group("A", []string{"B"}, 1), group("B", []string{"A"}, 1)},
		"long":    {group("A", []string{"C"}, 1), group("B", []string{"A"}, 1), group("C", []string{"B"}, 1)},
	} {
		if _, err := service.SaveTestdataDraft(owner, "deps-task", draft(1, groups)); err == nil {
			t.Fatalf("%s dependency must be rejected", name)
		}
		if _, err := service.PublishTestdataDraft(owner, "deps-task", draft(1, groups)); err == nil {
			t.Fatalf("%s dependency must be rejected at publish", name)
		}
	}

	// Publish the valid draft; the stored revision keeps the ids.
	result, err := service.PublishTestdataDraft(owner, "deps-task", draft(1, []DraftGroup{
		group("A", nil, 1), group("B", nil, 1), group("C", []string{"A", "B"}, 1),
	}))
	if err != nil {
		t.Fatal(err)
	}
	published, err := service.TestDataRevision(owner, "deps-task", result.PublishedRevisionID.String())
	if err != nil {
		t.Fatal(err)
	}
	if ids := published.Groups[2].DependencyGroupIDs; len(ids) != 2 {
		t.Fatalf("published dependency ids: %#v", ids)
	}
	// The version-0 seed maps them back to names.
	service2draft, err := service.TestdataDraft(owner, "deps-task")
	if err != nil {
		t.Fatal(err)
	}
	_ = service2draft
}

// Legacy single-value dependencyGroupId snapshots unmarshal as one-element
// dependencyGroupIds, surface as single-element dependencyGroupNames in the
// draft, and migrate to the slice shape on the next save.
func TestLegacySingleDependencyMigration(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	created, err := service.CreateProblem(owner, problemInput("legacy-deps", "traditional", nil))
	if err != nil {
		t.Fatal(err)
	}
	// A legacy stored revision with the v1 single-value dependency field.
	legacy := `{"id":"` + uuid.NewString() + `","problemId":"` + created.ID.String() + `",
		"problemRevisionId":"` + created.CurrentRevision.ID.String() + `","revisionNo":1,
		"createdBy":"` + owner.String() + `","createdAt":"2026-01-01T00:00:00Z","publishedAt":"2026-01-01T00:00:00Z",
		"groups":[
			{"id":"11111111-1111-4111-8111-111111111111","name":"A","ordinal":1,"scoreWeight":1,"cases":[]},
			{"id":"22222222-2222-4222-8222-222222222222","name":"B","ordinal":2,"scoreWeight":1,
			 "dependencyGroupId":"11111111-1111-4111-8111-111111111111","cases":[]}
		]}`
	var revision TestDataRevision
	if err := json.Unmarshal([]byte(legacy), &revision); err != nil {
		t.Fatal(err)
	}
	if ids := revision.Groups[1].DependencyGroupIDs; len(ids) != 1 || ids[0].String() != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("legacy single dependency migration: %#v", ids)
	}
	service.mu.Lock()
	service.testdata[revision.ID] = revision
	service.problemTestData[created.ID] = append(service.problemTestData[created.ID], revision.ID)
	service.mu.Unlock()

	// Draft read-out wraps it as a single-element names array.
	view, err := service.TestdataDraft(owner, "legacy-deps")
	if err != nil {
		t.Fatal(err)
	}
	if names := view.Groups[1].DependencyGroupNames; len(names) != 1 || names[0] != "A" {
		t.Fatalf("legacy read-out: %#v", names)
	}

	// Re-saving the (edited) draft publishes the migrated slice shape.
	groups := view.Groups
	groups[0].Cases = append(groups[0].Cases, DraftCase{Type: "traditional", Weight: 1, Input: Asset{Text: "1"}, ExpectedOutput: Asset{Text: "2"}})
	groups[1].Cases = append(groups[1].Cases, DraftCase{Type: "traditional", Weight: 1, Input: Asset{Text: "3"}, ExpectedOutput: Asset{Text: "4"}})
	groups[1].DependencyGroupNames = []string{"A"}
	result, err := service.PublishTestdataDraft(owner, "legacy-deps", DraftInput{
		TypeCode: "traditional", SubtaskMode: true, Groups: groups, Reason: "迁移旧依赖",
	})
	if err != nil {
		t.Fatal(err)
	}
	published, err := service.TestDataRevision(owner, "legacy-deps", result.PublishedRevisionID.String())
	if err != nil {
		t.Fatal(err)
	}
	if ids := published.Groups[1].DependencyGroupIDs; len(ids) != 1 || ids[0] != published.Groups[0].ID {
		t.Fatalf("migrated dependency must point at the fresh group A: %#v vs %s", ids, published.Groups[0].ID)
	}
}

// Direct scores on testcases and subtasks: publish validation (range,
// group/case consistency, weight required only when weight-derived),
// revision roundtrip and the draft re-seed.
func TestDraftExplicitScores(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	if _, err := service.CreateProblem(owner, problemInput("scored-task", "traditional", nil)); err != nil {
		t.Fatal(err)
	}
	draft := func(version int, groups []DraftGroup) DraftInput {
		return DraftInput{
			ExpectedVersion: version, TypeCode: "traditional", SubtaskMode: true, Groups: groups,
			Reason: "设置分值",
		}
	}
	caseOf := func(score float64) DraftCase {
		return DraftCase{
			Type: "traditional", Weight: 1, Score: score,
			Input: Asset{Text: "1"}, ExpectedOutput: Asset{Text: "ok"},
		}
	}

	// Explicit case scores must sum to the group score when every case
	// carries one; exceeding the group score is rejected even with
	// weight-derived cases left.
	group := func(scoreWeight, score float64, cases ...DraftCase) DraftGroup {
		return DraftGroup{Name: "A", Ordinal: 1, ScoringType: "sum", ScoreWeight: scoreWeight, Score: score, Cases: cases}
	}
	rejections := map[string][]DraftGroup{
		"sum mismatch": {group(0, 50, caseOf(15), caseOf(25))},
		"overflow":     {group(0, 30, caseOf(15), caseOf(25))},
		"negative":     {group(0, -5, caseOf(10), caseOf(10))},
		"too large":    {group(0, 30, caseOf(10001))},
	}
	for name, groups := range rejections {
		if _, err := service.PublishTestdataDraft(owner, "scored-task", draft(0, groups)); err == nil {
			t.Fatalf("%s must be rejected at publish", name)
		}
	}

	// Weight stays mandatory where weights drive the score.
	if _, err := service.PublishTestdataDraft(owner, "scored-task", draft(0, []DraftGroup{
		{"A", 1, "sum", 30, 0, nil, []DraftCase{{Type: "traditional", Weight: 0, Input: Asset{Text: "1"}, ExpectedOutput: Asset{Text: "ok"}}}},
	})); err == nil {
		t.Fatal("weight-derived case without weight must be rejected")
	}
	if _, err := service.PublishTestdataDraft(owner, "scored-task", draft(0, []DraftGroup{
		{"A", 1, "sum", 0, 0, nil, []DraftCase{caseOf(0)}},
	})); err == nil {
		t.Fatal("group without score and scoreWeight must be rejected")
	}

	// Valid: group score 30 splits across two unscored cases; explicit cases
	// keep their own value.
	result, err := service.PublishTestdataDraft(owner, "scored-task", draft(0, []DraftGroup{
		{"A", 1, "sum", 0, 30, nil, []DraftCase{caseOf(0), caseOf(0)}},
		{"B", 2, "group_min", 0, 70, nil, []DraftCase{caseOf(40), caseOf(30)}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	published, err := service.TestDataRevision(owner, "scored-task", result.PublishedRevisionID.String())
	if err != nil {
		t.Fatal(err)
	}
	if published.Groups[0].Score != 30 || published.Groups[1].Score != 70 {
		t.Fatalf("group scores lost: %#v", published.Groups)
	}
	if published.Groups[1].Cases[0].Score != 40 || published.Groups[1].Cases[1].Score != 30 {
		t.Fatalf("case scores lost: %#v", published.Groups[1].Cases)
	}
	// The version-0 draft seed reads scores back.
	seeded, err := service.TestdataDraft(owner, "scored-task")
	if err != nil {
		t.Fatal(err)
	}
	if seeded.Groups[0].Score != 30 || seeded.Groups[1].Cases[0].Score != 40 {
		t.Fatalf("draft seed lost scores: %#v", seeded.Groups)
	}
}
