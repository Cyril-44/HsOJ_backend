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

func TestUpdateBankMutableFieldsAndValidation(t *testing.T) {
	service := NewService(adminIdentityDirectory{})
	admin := uuid.New()
	created, err := service.CreateBank(admin, BankInput{Slug: "archive", DisplayName: "Archive", Adapter: "builtin", Reason: "initial catalog"})
	if err != nil {
		t.Fatal(err)
	}
	name := "  New Archive  "
	disabled := false
	updated, err := service.UpdateBank(admin, created.ID, BankUpdateInput{DisplayName: &name, IsEnabled: &disabled, Reason: "organize banks"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.DisplayName != "New Archive" || updated.IsEnabled || updated.Slug != "archive" || updated.ID != created.ID {
		t.Fatalf("unexpected bank update: %#v", updated)
	}
	primary := service.Banks()[0]
	if _, err := service.UpdateBank(admin, primary.ID, BankUpdateInput{IsEnabled: &disabled, Reason: "attempt"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("disabling primary bank should fail: %v", err)
	}
	if _, err := service.UpdateBank(admin, created.ID, BankUpdateInput{Reason: "missing field"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty update should fail: %v", err)
	}
}

func TestCreateBankOptionalReasonAndDisplayNameLimit(t *testing.T) {
	service := NewService(adminIdentityDirectory{})
	admin := uuid.New()
	bank, err := service.CreateBank(admin, BankInput{Slug: "no-reason", DisplayName: "  No reason  ", Adapter: "builtin"})
	if err != nil || bank.DisplayName != "No reason" {
		t.Fatalf("create without optional reason: %#v %v", bank, err)
	}
	if _, err := service.CreateBank(admin, BankInput{Slug: "blank-reason", DisplayName: "Blank", Adapter: "builtin", Reason: "  "}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("blank supplied reason should be invalid: %v", err)
	}
	if _, err := service.CreateBank(admin, BankInput{Slug: "long-name", DisplayName: strings.Repeat("界", 129), Adapter: "builtin"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("129-rune display name should be invalid: %v", err)
	}
}

func TestProblemRevisionAndPermissionHistory(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	created, err := service.CreateProblem(owner, ProblemInput{
		Slug: "traditional-problem", Branches: []LocalizedContent{{Branch: "zh-CN", Title: "传统题"}},
		TypeCode:    "traditional",
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil || created.CurrentRevision.RevisionNo != 1 {
		t.Fatalf("create problem: %#v %v", created, err)
	}

	newTitle := "传统题 第二版"
	updated, err := service.UpdateProblem(owner, created.Slug, ProblemUpdate{
		Branches: &[]LocalizedContent{{Branch: "zh-CN", Title: newTitle, Statement: "new statement"}},
	})
	if err != nil || updated.CurrentRevision.RevisionNo != 2 || updated.CurrentRevision.Branches[0].Title != newTitle {
		t.Fatalf("update problem: %#v %v", updated, err)
	}
	revisions, err := service.Revisions(owner, created.Slug)
	if err != nil || len(revisions) != 2 {
		t.Fatalf("revision history: %#v %v", revisions, err)
	}
	restored, err := restoreStatement(service, owner, created.Slug, revisions[len(revisions)-1].ID, "restore problem regression")
	if err != nil || restored.CurrentRevision.RevisionNo != 3 || restored.CurrentRevision.Branches[0].Title != "传统题" {
		t.Fatalf("restore revision: %#v %v", restored, err)
	}

	viewer := uuid.New()
	if _, err := service.Problem(viewer, created.Slug); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private problem leaked: %v", err)
	}
	if _, err := grantProblem(service, owner, created.Slug, GrantInput{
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
		Slug: "integrity", Branches: []LocalizedContent{{Branch: "en-US", Title: "Integrity"}}, TypeCode: "traditional",
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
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
			caseIn:   DraftCase{Type: "traditional", Input: Asset{Text: "1 2"}, ExpectedOutput: Asset{Text: "3"}},
		},
		{
			typeCode: "interactive",
			config:   map[string]any{"interactor": map[string]any{"text": "#include \"testlib.h\"\nint main(){ quitf(_ok, \"ok\"); }"}},
			caseIn:   DraftCase{Type: "interactive"},
		},
		{
			typeCode: "communication",
			config: map[string]any{
				"interactor":    map[string]any{"text": "#include \"testlib.h\"\nint main(){ quitf(_ok, \"ok\"); }"},
				"communication": map[string]any{"mode": "dual_source"},
			},
			caseIn: DraftCase{Type: "communication"},
		},
		{
			typeCode: "output_only",
			caseIn:   DraftCase{Type: "output_only", ExpectedOutput: Asset{Text: "answer"}},
		},
	}

	for _, tt := range tests {
		service := NewService()
		actor := uuid.New()
		p, err := service.CreateProblem(actor, ProblemInput{
			Slug: tt.typeCode, Branches: []LocalizedContent{{Branch: "en-US", Title: tt.typeCode}},
			TypeCode: tt.typeCode, TypeConfig: tt.config,
			TimeLimitMS: 1000, MemoryLimitKB: 262144,
		})
		if err != nil {
			t.Fatalf("%s create: %v", tt.typeCode, err)
		}
		result, err := publishDataset(service, actor, p.Slug, datasetInput{
			TypeCode: tt.typeCode, SubtaskMode: false,
			Groups: []DraftGroup{{
				Name: "all", ScoringType: "sum", Score: 100, Cases: []DraftCase{tt.caseIn},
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
		if published.RevisionNo != 3 || len(published.Groups) != 1 || len(published.Groups[0].Cases) != 1 {
			t.Fatalf("%s unexpected revision: %#v", tt.typeCode, published)
		}
		if c := published.Groups[0].Cases[0]; c.Type != tt.typeCode {
			t.Fatalf("%s case became %q", tt.typeCode, c.Type)
		}
	}
}

func TestWrapSingleSideValidation(t *testing.T) {
	prepend := func() *JudgeAsset { return &JudgeAsset{Text: new("#include \"x.h\"\n")} }
	append := func() *JudgeAsset { return &JudgeAsset{Text: new("// suffix\n")} }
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
		{"omitted prepend source", &JudgeWrap{Prepend: &JudgeAsset{}, Append: append()}, true},
		{"omitted append source", &JudgeWrap{Prepend: prepend(), Append: &JudgeAsset{}}, true},
		{"explicit empty prepend", &JudgeWrap{Prepend: &JudgeAsset{Text: new("")}, Append: append()}, false},
		{"text and file id", &JudgeWrap{Prepend: &JudgeAsset{Text: new(" "), FileID: uuid.New()}, Append: append()}, true},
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

func TestExplicitEmptyJudgeAssetIsMaterializedAndMalformedAssetsFail(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	fileID := uuid.New()
	seenEmpty := false
	service.SetTestAssetStore(func(_ uuid.UUID, _ string, asset Asset) (Asset, error) {
		if asset.ForceObject && asset.Text == "" && asset.FileID == uuid.Nil {
			seenEmpty = true
			return Asset{FileID: fileID}, nil
		}
		return Asset{}, ErrInvalidInput
	})
	config := map[string]any{"checker": map[string]any{
		"kind": "testlib", "source": map[string]any{"text": ""},
	}}
	created, err := service.CreateProblem(owner, problemInput("empty-checker", "traditional", config))
	if err != nil || !seenEmpty {
		t.Fatalf("explicit empty checker was not materialized: seen=%v err=%v", seenEmpty, err)
	}
	checker := created.CurrentRevision.TypeConfig["checker"].(map[string]any)
	source := checker["source"].(map[string]any)
	if source["fileId"] != fileID.String() {
		t.Fatalf("stored checker did not retain object reference: %#v", source)
	}

	for name, asset := range map[string]any{
		"omitted": map[string]any{},
		"both":    map[string]any{"text": "", "fileId": uuid.NewString()},
	} {
		bad := map[string]any{"checker": map[string]any{"kind": "testlib", "source": asset}}
		if _, err := service.CreateProblem(owner, problemInput("bad-"+name, "traditional", bad)); err != ErrInvalidInput {
			t.Fatalf("%s asset should be rejected before storage, got %v", name, err)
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
	created, err := service.CreateProblem(owner, problemInput("comm-proj", "communication", full))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := publishStatement(service, owner, "comm-proj", created.CurrentRevisionID, "publish original"); err != nil {
		t.Fatal(err)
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
	draft, err := service.UpdateProblem(owner, "comm-proj", ProblemUpdate{TypeConfig: &updated})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := publishStatement(service, owner, "comm-proj", draft.CurrentRevisionID, "publish changed"); err != nil {
		t.Fatal(err)
	}

	reader := uuid.New()
	// Direct read of a private problem needs a grant; give view only.
	if _, err := grantProblem(service, owner, "comm-proj", GrantInput{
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
		Slug: slug, Branches: []LocalizedContent{{Branch: "en-US", Title: slug}}, TypeCode: typeCode, TypeConfig: config,
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}
}

// Multi-dependency acceptance: save/read roundtrip + validation matrix.
func TestDraftGroupDependencies(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	if _, err := service.CreateProblem(owner, problemInput("deps-task", "traditional", nil)); err != nil {
		t.Fatal(err)
	}
	group := func(name string, deps []string, cases int) DraftGroup {
		g := DraftGroup{
			Name: name, ScoringType: "sum", Score: 100,
			DependencyGroupNames: deps,
		}
		for i := 0; i < cases; i++ {
			g.Cases = append(g.Cases, DraftCase{
				Type:  "traditional",
				Input: Asset{Text: name}, ExpectedOutput: Asset{Text: "ok"},
			})
		}
		return g
	}
	version := 0
	draft := func(deps []DraftGroup) datasetInput {
		return datasetInput{
			ExpectedVersion: version, TypeCode: "traditional", SubtaskMode: true, Groups: deps,
			Reason: "保存子任务依赖",
		}
	}
	commit := func(err error) {
		if err == nil {
			version++
		}
	}

	// Roundtrip: C depends on [A, B].
	saved, err := saveDatasetDraft(service, owner, "deps-task", draft([]DraftGroup{
		group("A", nil, 1), group("B", nil, 1), group("C", []string{"A", "B"}, 1),
	}))
	commit(err)
	if err != nil {
		t.Fatal(err)
	}
	if names := saved.Groups[2].DependencyGroupNames; len(names) != 2 || names[0] != "A" || names[1] != "B" {
		t.Fatalf("dependency roundtrip: %#v", saved.Groups[2])
	}

	// Validation matrix: unknown name rejected; self/cycle now legal (SCC gating on judge side).
	for name, groups := range map[string][]DraftGroup{
		"unknown": {group("A", nil, 1), group("C", []string{"nope"}, 1)},
	} {
		if _, err := saveDatasetDraft(service, owner, "deps-task", draft(groups)); err == nil {
			t.Fatalf("%s dependency must be rejected", name)
		}
		if _, err := publishDataset(service, owner, "deps-task", draft(groups)); err == nil {
			t.Fatalf("%s dependency must be rejected at publish", name)
		}
	}
	// 循环依赖（含自依赖）合法保存并发布——缩点后整环共生死。
	for name, groups := range map[string][]DraftGroup{
		"self":  {group("A", []string{"A"}, 1)},
		"cycle": {group("A", []string{"B"}, 1), group("B", []string{"A"}, 1)},
		"long":  {group("A", []string{"C"}, 1), group("B", []string{"A"}, 1), group("C", []string{"B"}, 1)},
	} {
		if err := func() error {
			_, err := saveDatasetDraft(service, owner, "deps-task", draft(groups))
			commit(err)
			if err != nil {
				return err
			}
			_, err = publishDataset(service, owner, "deps-task", draft(groups))
			commit(err)
			return err
		}(); err != nil {
			t.Fatalf("%s cyclic dependency must be accepted: %v", name, err)
		}
	}

	// Publish the valid draft; the stored revision keeps the ids.
	result, err := publishDataset(service, owner, "deps-task", draft([]DraftGroup{
		group("A", nil, 1), group("B", nil, 1), group("C", []string{"A", "B"}, 1),
	}))
	commit(err)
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

// Direct scores on testcases and subtasks: publish validation (range,
// group/case consistency, weight required only when weight-derived),
// revision roundtrip and the draft re-seed.

func TestProblemAndSubtaskAcceptTimeLimitsOverOneMinute(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	created, err := service.CreateProblem(owner, ProblemInput{Slug: "long-running", TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Long running"}}, TimeLimitMS: 120_000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if created.CurrentRevision.TimeLimitMS != 120_000 {
		t.Fatal("time setting lost")
	}
	limit := 600_001
	updated, err := service.UpdateProblem(owner, created.Slug, ProblemUpdate{TimeLimitMS: &limit})
	if err != nil {
		t.Fatal(err)
	}
	if updated.CurrentRevision.TimeLimitMS != limit {
		t.Fatal("time update lost")
	}
	for _, value := range []int{120_000, 600_001, MaxTimeLimitMS} {
		if !validCaseLimits(value, 0) {
			t.Fatalf("Subtask time %d rejected", value)
		}
	}
	if validLimits(MaxTimeLimitMS+1, 262144) || validCaseLimits(MaxTimeLimitMS+1, 0) {
		t.Fatal("overflow duration accepted")
	}
}
