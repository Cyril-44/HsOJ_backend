package problem

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

type workspaceIdentities struct {
	admin       uuid.UUID
	memberships map[uuid.UUID]map[uuid.UUID]teamModel.Role
	managers    map[uuid.UUID]bool
}

func (i *workspaceIdentities) IsAdmin(id uuid.UUID) bool { return id == i.admin }
func (i *workspaceIdentities) CanManageSiteResource(id uuid.UUID, permission teamModel.Permission) bool {
	return permission == teamModel.PermProblemManageAll && i.managers[id]
}
func (i *workspaceIdentities) TeamIDsForUser(id uuid.UUID) []uuid.UUID {
	out := []uuid.UUID{}
	for group := range i.memberships[id] {
		out = append(out, group)
	}
	return out
}
func (i *workspaceIdentities) TeamRolesForUser(id uuid.UUID) map[uuid.UUID]teamModel.Role {
	return i.memberships[id]
}
func workspaceFixture(t *testing.T) (*Service, *workspaceIdentities, uuid.UUID, uuid.UUID, string) {
	t.Helper()
	owner, reader := uuid.New(), uuid.New()
	identities := &workspaceIdentities{admin: uuid.New(), memberships: map[uuid.UUID]map[uuid.UUID]teamModel.Role{}}
	s := NewService(identities)
	p, err := s.CreateProblem(owner, ProblemInput{Slug: "workspace", TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Original", Statement: "old"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishEditor(owner, p.Slug, SectionVersions{Statement: 1, Config: 1, Testdata: 1}, "initial publication"); err != nil {
		t.Fatal(err)
	}
	return s, identities, owner, reader, p.Slug
}
func TestWorkspaceAtomicPublicationAndRestore(t *testing.T) {
	s, _, owner, reader, slug := workspaceFixture(t)
	if _, err := s.BatchGrants(owner, slug, BatchGrantInput{ExpectedRevision: 0, Subjects: []GrantSubject{{SubjectSitewide, uuid.Nil}}, Permissions: []Permission{PermissionView}, Effect: "allow", Reason: "publish audience"}); err != nil {
		t.Fatal(err)
	}
	before, _ := s.Editor(owner, slug)
	branches := []LocalizedContent{{Branch: "Default", Title: "Changed", Statement: "new"}}
	tags := []string{"Graph"}
	groups := []DraftGroup{{Name: "Sub1", ScoringType: "sum", Score: 100, Cases: []DraftCase{{Type: "traditional", Input: Asset{Text: "1"}, ExpectedOutput: Asset{Text: "2"}}}}}
	saved, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevisions: before.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: "save all modules"}, Metadata: &ProblemMetaUpdate{Tags: &tags}, Testdata: &EditorTestdata{Groups: groups}})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Version != before.Version+1 {
		t.Fatal("one editor patch must append exactly one global revision")
	}
	public, err := s.ReaderProblem(reader, slug)
	if err != nil || public.CurrentRevision.Branches[0].Title != "Original" || len(public.Tags) != 0 {
		t.Fatalf("draft leaked: %v", err)
	}
	if _, err := s.LatestPublishedTestData(reader, slug); !errors.Is(err, ErrNotFound) {
		t.Fatal("draft dataset became active")
	}
	history, err := s.History(owner, slug, "", 1, 20)
	if err != nil || history.Total != 3 {
		t.Fatalf("history=%d err=%v", history.Total, err)
	}
	detail, err := s.HistoryDetail(owner, slug, saved.RevisionID)
	if err != nil || detail.Testdata == nil || detail.Testdata.Groups[0].Score != 100 {
		t.Fatalf("testdata history lost: %v", err)
	}
	published, err := s.PublishEditor(owner, slug, saved.SectionVersions, "publish all modules")
	if err != nil {
		t.Fatal(err)
	}
	public, err = s.ReaderProblem(reader, slug)
	if err != nil || public.CurrentRevision.Branches[0].Title != "Changed" || len(public.Tags) != 1 {
		t.Fatalf("publication split modules: %v", err)
	}
	data, err := s.LatestPublishedTestData(reader, slug)
	if err != nil || data.Groups[0].Score != 100 || data.ProblemRevisionID != published.RevisionID {
		t.Fatalf("judging did not pin whole revision: %v", err)
	}
	originalDatasetID := data.ID
	contentOnly := []LocalizedContent{{Branch: "Default", Title: "Content-only publication"}}
	current, _ := s.Editor(owner, slug)
	nextDraft, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevisions: current.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &contentOnly, Reason: "edit statement only"}})
	if err != nil {
		t.Fatal(err)
	}
	published, err = s.PublishEditor(owner, slug, nextDraft.SectionVersions, "reuse unchanged dataset")
	if err != nil {
		t.Fatal(err)
	}
	data, err = s.LatestPublishedTestData(reader, slug)
	if err != nil || data.ID != originalDatasetID || data.ProblemRevisionID != published.RevisionID {
		t.Fatal("content publication copied dataset or retained an old publication pin", err)
	}
	if _, err := s.PatchEditor(owner, slug, EditorPatch{ExpectedRevisions: saved.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: "stale statement"}}); !errors.Is(err, ErrRevisionConflict) {
		t.Fatal("stale same-section edit overwrote head")
	}
	restored, err := s.RestoreEditor(owner, slug, before.CurrentRevision.ID, published.Version, nil, "restore original")
	if err != nil {
		t.Fatal(err)
	}
	public, _ = s.ReaderProblem(reader, slug)
	if public.CurrentRevision.Branches[0].Title != "Content-only publication" {
		t.Fatal("restore published automatically")
	}
	if _, err := s.PublishEditor(owner, slug, restored.SectionVersions, "publish empty original dataset"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LatestPublishedTestData(reader, slug); !errors.Is(err, ErrNotFound) {
		t.Fatal("empty restored dataset fell back to an older published dataset")
	}
}

func TestProblemManagerGetsOwnerRightsAndRevokesImmediately(t *testing.T) {
	owner, manager := uuid.New(), uuid.New()
	identities := &workspaceIdentities{admin: uuid.New(), memberships: map[uuid.UUID]map[uuid.UUID]teamModel.Role{}, managers: map[uuid.UUID]bool{manager: true}}
	s := NewService(identities)
	private, err := s.CreateProblem(owner, ProblemInput{Slug: "catalog-private", TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Private Published"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s, owner, private.Slug, private.CurrentRevisionID, "publish private problem"); err != nil {
		t.Fatal(err)
	}
	if _, err := grantProblem(s, owner, private.Slug, GrantInput{Subject: SubjectUser, SubjectID: manager, Permission: PermissionView, Effect: EffectDeny, Reason: "explicit denial"}); err != nil {
		t.Fatal(err)
	}
	draft, err := s.CreateProblem(owner, ProblemInput{Slug: "catalog-draft", TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Draft Only"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	items, total, err := s.ListProblemPage(manager, ListFilter{}, 1, 20)
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("manager default page=%+v total=%d err=%v", items, total, err)
	}
	items, total, err = s.ListProblemPage(manager, ListFilter{Scope: "public"}, 1, 20)
	if err != nil || total != 0 || len(items) != 0 {
		t.Fatalf("explicit public scope was broadened: %+v total=%d err=%v", items, total, err)
	}
	if got, err := s.ReaderProblem(manager, private.Slug); err != nil || got.CurrentRevision.Branches[0].Title != "Private Published" {
		t.Fatalf("manager could not read a private publication: %+v err=%v", got, err)
	}
	if got, err := s.ReaderProblem(manager, draft.Slug); err != nil || got.CurrentRevision.Branches[0].Title != "Draft Only" {
		t.Fatalf("manager could not read current draft: %+v err=%v", got, err)
	}
	if !s.Can(manager, private.Slug, PermissionManage) || !s.Can(manager, draft.Slug, PermissionEdit) {
		t.Fatal("problem manager did not receive resource management rights")
	}
	if _, err := s.ACL(manager, draft.Slug); err != nil {
		t.Fatalf("problem manager could not inspect ACL: %v", err)
	}
	snapshot, err := s.Editor(manager, draft.Slug)
	if err != nil {
		t.Fatalf("problem manager could not open editor: %v", err)
	}
	branches := []LocalizedContent{{Branch: "Default", Title: "Manager Draft", Statement: "updated"}}
	if _, err := s.PatchEditor(manager, draft.Slug, EditorPatch{ExpectedRevisions: snapshot.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: "manager edit"}}); err != nil {
		t.Fatalf("problem manager could not edit draft: %v", err)
	}
	if updated, err := s.ReaderProblem(manager, draft.Slug); err != nil || updated.CurrentRevision.Branches[0].Title != "Manager Draft" {
		t.Fatalf("problem manager draft update missing: %+v err=%v", updated, err)
	}
	if !s.Can(manager, private.Slug, PermissionView) {
		t.Fatal("manager did not override explicit problem denial")
	}
	identities.managers[manager] = false
	if _, err := s.ReaderProblem(manager, private.Slug); err != ErrNotFound {
		t.Fatalf("revoked problem manager could still read: %v", err)
	}
	items, total, err = s.ListProblemPage(manager, ListFilter{}, 1, 20)
	if err != nil || total != 0 || len(items) != 0 {
		t.Fatalf("revoked manager page=%+v total=%d err=%v", items, total, err)
	}
}
func TestWorkspaceACLPrecedenceAndDynamicRoles(t *testing.T) {
	s, identities, owner, reader, slug := workspaceFixture(t)
	team := uuid.New()
	grant := func(subject GrantSubject, permission Permission, effect string, roles ...teamModel.Role) {
		t.Helper()
		acl, _ := s.ACL(owner, slug)
		_, err := s.BatchGrants(owner, slug, BatchGrantInput{ExpectedRevision: acl.RevisionNo, Subjects: []GrantSubject{subject}, Permissions: []Permission{permission}, Effect: effect, TeamRoles: roles, Reason: "ACL regression"})
		if err != nil {
			t.Fatal(err)
		}
	}
	if s.Can(reader, slug, PermissionView) {
		t.Fatal("private problem granted access")
	}
	grant(GrantSubject{SubjectTeam, team}, PermissionEdit, "allow", teamModel.RoleAdmin)
	identities.memberships[reader] = map[uuid.UUID]teamModel.Role{team: teamModel.RoleMember}
	if s.Can(reader, slug, PermissionView) {
		t.Fatal("domain role filter ignored")
	}
	identities.memberships[reader][team] = teamModel.RoleAdmin
	if !s.Can(reader, slug, PermissionEdit) || !s.Can(reader, slug, PermissionView) || s.Can(reader, slug, PermissionManage) {
		t.Fatal("dynamic role grant or owner-only management broken")
	}
	grant(GrantSubject{SubjectUser, reader}, PermissionEdit, "deny")
	if s.Can(reader, slug, PermissionEdit) || !s.Can(reader, slug, PermissionView) {
		t.Fatal("edit denial incorrectly removed view or allowed edit")
	}
	grant(GrantSubject{SubjectUser, reader}, PermissionView, "deny")
	if !s.ExplicitlyDenied(reader, slug) || s.Can(reader, slug, PermissionView) {
		t.Fatal("view deny did not beat domain allow")
	}
	grant(GrantSubject{SubjectSitewide, uuid.Nil}, PermissionView, "allow")
	if s.Can(reader, slug, PermissionView) {
		t.Fatal("site-wide allow bypassed personal denial")
	}
	if !s.Can(owner, slug, PermissionManage) || !s.Can(identities.admin, slug, PermissionEdit) {
		t.Fatal("owner or admin lost inherent authority")
	}
	outsider := uuid.New()
	if !s.Can(outsider, slug, PermissionView) {
		t.Fatal("root domain did not match logged-in user")
	}
	acl, _ := s.ACL(owner, slug)
	past := time.Now().Add(-time.Minute)
	if _, err := s.BatchGrants(owner, slug, BatchGrantInput{ExpectedRevision: acl.RevisionNo, Subjects: []GrantSubject{{SubjectUser, outsider}}, Permissions: []Permission{PermissionEdit}, Effect: "allow", ExpiresAt: &past, Reason: "expired grant"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("expired new grant accepted")
	}
}

func TestInitialACLUsesTheSameSubjectRulesAsBatchUpdates(t *testing.T) {
	s, _, owner, _, _ := workspaceFixture(t)
	team := uuid.New()
	past := time.Now().Add(-time.Minute)
	for _, entry := range []GrantInput{
		{Subject: SubjectUser, SubjectID: owner, Permission: PermissionView, Effect: EffectAllow, TeamRoles: []teamModel.Role{teamModel.RoleAdmin}},
		{Subject: SubjectTeam, SubjectID: team, Permission: PermissionEdit, Effect: EffectAllow, ExpiresAt: &past},
	} {
		_, err := s.CreateProblem(owner, ProblemInput{Slug: "invalid-acl", TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Invalid initial ACL"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144, Grants: []GrantInput{entry}})
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatal("creation bypassed ACL validation", err)
		}
		if s.Can(owner, "invalid-acl", PermissionManage) {
			t.Fatal("invalid ACL left a partial problem")
		}
	}
}
