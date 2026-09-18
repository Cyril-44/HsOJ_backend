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
		caseIn   CaseInput
	}{
		{
			typeCode: "traditional",
			caseIn:   CaseInput{Input: Asset{Text: "1 2"}, ExpectedOutput: Asset{Text: "3"}},
		},
		{
			typeCode: "interactive",
			config:   map[string]any{"interactor": map[string]any{"text": "#include \"testlib.h\"\nint main(){ quitf(_ok, \"ok\"); }"}},
			caseIn:   CaseInput{Config: map[string]any{"channel": "stdio"}},
		},
		{
			typeCode: "communication",
			config: map[string]any{
				"interactor":    map[string]any{"text": "#include \"testlib.h\"\nint main(){ quitf(_ok, \"ok\"); }"},
				"communication": map[string]any{"mode": "dual_source"},
			},
			caseIn: CaseInput{Config: map[string]any{"role": "server"}},
		},
		{
			typeCode: "output_only",
			caseIn:   CaseInput{ExpectedOutput: Asset{Text: "answer"}},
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
		revision, err := service.CreateTestData(actor, p.Slug, TestDataInput{Groups: []GroupInput{{
			Name: "all", Cases: []CaseInput{tt.caseIn},
		}}})
		if err != nil {
			t.Fatalf("%s testdata: %v", tt.typeCode, err)
		}
		if revision.RevisionNo != 1 || len(revision.Groups) != 1 || len(revision.Groups[0].Cases) != 1 {
			t.Fatalf("%s unexpected revision: %#v", tt.typeCode, revision)
		}
		c := revision.Groups[0].Cases[0]
		if c.Type != tt.typeCode {
			t.Fatalf("%s case became %q", tt.typeCode, c.Type)
		}
		if _, err := service.PublishTestData(actor, p.Slug, revision.ID.String(), "publish testdata regression"); err != nil {
			t.Fatalf("%s publish: %v", tt.typeCode, err)
		}
	}
}

func TestTestCaseMutationCreatesNewRevision(t *testing.T) {
	service := NewService()
	owner := uuid.New()
	p, err := service.CreateProblem(owner, ProblemInput{
		Slug: "mutation", Locale: "en-US", Title: "Mutation", TypeCode: "traditional",
		Visibility: VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := service.CreateTestData(owner, p.Slug, TestDataInput{Groups: []GroupInput{{
		Name: "samples", Cases: []CaseInput{{Input: Asset{Text: "1"}, ExpectedOutput: Asset{Text: "2"}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	caseID := created.Groups[0].Cases[0].ID
	updated, err := service.UpdateCase(owner, caseID.String(), CaseInput{
		Input:          Asset{Text: "3"},
		ExpectedOutput: Asset{Text: "4"},
		Weight:         pointer(2.0),
	})
	if err != nil || updated.RevisionNo != 2 || updated.Groups[0].Cases[0].Input.Text != "3" {
		t.Fatalf("case update: %#v %v", updated, err)
	}
	final, err := service.DeleteCase(owner, updated.Groups[0].Cases[0].ID.String(), "delete testcase regression")
	if err != nil || final.RevisionNo != 3 || len(final.Groups[0].Cases) != 0 {
		t.Fatalf("case delete: %#v %v", final, err)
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
