package problem

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

type sqlWorkspaceIdentities struct {
	accounts *auth.Service
	domains  *teamModel.Service
}

func (i sqlWorkspaceIdentities) IsAdmin(id uuid.UUID) bool { return i.accounts.IsAdmin(id) }
func (i sqlWorkspaceIdentities) TeamIDsForUser(id uuid.UUID) []uuid.UUID {
	roles, err := i.domains.MemberRoles(id)
	if err != nil {
		panic(err)
	}
	out := []uuid.UUID{}
	for d := range roles {
		out = append(out, d)
	}
	return out
}
func (i sqlWorkspaceIdentities) TeamRolesForUser(id uuid.UUID) map[uuid.UUID]teamModel.Role {
	roles, err := i.domains.MemberRoles(id)
	if err != nil {
		panic(err)
	}
	return roles
}

func TestSQLWorkspaceUsesOnePublishedSnapshot(t *testing.T) {
	dsn := os.Getenv("UNIFIED_MODEL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated current-schema database")
	}
	database, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.DB.Close()
	accounts := auth.New("isolated-model-access", "isolated-model-refresh", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	register := func(name string) auth.User {
		t.Helper()
		user, _, err := accounts.Register(uuid.NewString()+"@model.example", "password1234", name)
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	bootstrap := register("Bootstrap")
	owner, reader := register("Owner"), register("Reader")
	domains := teamModel.NewService(accounts)
	if err := domains.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	open := func() *Service {
		p := NewService(sqlWorkspaceIdentities{accounts, domains})
		if err := p.UseDatabase(database.DB); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first, second := open(), open()
	slug := "model-" + uuid.NewString()
	created, err := first.CreateProblem(owner.ID, ProblemInput{Slug: slug, TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Original"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144, Grants: []GrantInput{{Subject: SubjectSitewide, Permission: PermissionView, Effect: EffectAllow}}})
	if err != nil {
		t.Fatal(err)
	}
	initialACL, err := first.ACL(owner.ID, slug)
	if err != nil {
		t.Fatal(err)
	}
	historicalACL, err := second.ACLHistoryDetail(owner.ID, slug, initialACL.ID)
	if err != nil || historicalACL.ID != initialACL.ID || len(historicalACL.Items) != 1 {
		t.Fatal("SQL ACL history missing", err)
	}
	if _, err = second.ACLHistoryDetail(reader.ID, slug, initialACL.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("reader accessed ACL history", err)
	}
	if _, err = second.ACLHistoryDetail(owner.ID, slug, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing SQL ACL snapshot must return not found", err)
	}
	initialEditor, err := first.Editor(owner.ID, slug)
	if err != nil {
		t.Fatal(err)
	}
	published, err := first.PublishEditor(owner.ID, slug, initialEditor.SectionVersions, "publish statement")
	if err != nil {
		t.Fatal(err)
	}
	rows, total, err := second.ListProblemPage(reader.ID, ListFilter{Scope: "public"}, 1, 50)
	if err != nil || total < 1 || len(rows) < 1 {
		t.Fatalf("directory failed: total=%d err=%v", total, err)
	}
	editor, err := second.Editor(owner.ID, slug)
	if err != nil || editor.Version != published.Version {
		t.Fatalf("editor failed: %v", err)
	}
	noOpBranches := cloneBranches(editor.CurrentRevision.Branches)
	noOp, err := first.PatchEditor(owner.ID, slug, EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &noOpBranches, Reason: "unchanged statement"}})
	if err != nil || noOp.Version != editor.Version || noOp.SectionVersions != editor.SectionVersions {
		t.Fatalf("SQL no-op editor patch wrote history: %+v %v", noOp, err)
	}
	branches := []LocalizedContent{{Branch: "Default", Title: "Latest"}}
	groups := []DraftGroup{{Name: "Sub1", ScoringType: "sum", Score: 10, Cases: []DraftCase{{Type: "traditional", Input: Asset{FileID: uuid.New()}, ExpectedOutput: Asset{FileID: uuid.New()}}}}}
	saved, err := first.PatchEditor(owner.ID, slug, EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: "save full draft"}, Testdata: &EditorTestdata{Groups: groups}})
	if err != nil {
		t.Fatal(err)
	}
	if saved.SectionVersions.Statement != editor.SectionVersions.Statement+1 || saved.SectionVersions.Testdata != editor.SectionVersions.Testdata+1 || saved.SectionVersions.Config != editor.SectionVersions.Config {
		t.Fatalf("SQL section versions did not advance independently: before=%+v after=%+v", editor.SectionVersions, saved.SectionVersions)
	}
	statementHistory, err := second.SectionHistory(owner.ID, slug, "statement", 1, 20)
	if err != nil || statementHistory.Total != 2 || statementHistory.Items[0].SourceRevisionID != saved.RevisionID {
		t.Fatalf("SQL statement history missing: %+v %v", statementHistory, err)
	}
	testdataHistory, err := second.SectionHistory(owner.ID, slug, "testdata", 1, 20)
	if err != nil || testdataHistory.Total != 2 || testdataHistory.Items[0].SourceRevisionID != saved.RevisionID {
		t.Fatalf("SQL testdata history missing: %+v %v", testdataHistory, err)
	}
	visible, err := second.ReaderProblem(reader.ID, slug)
	if err != nil || visible.CurrentRevision.Branches[0].Title != "Original" {
		t.Fatalf("draft leaked across instance: %v", err)
	}
	if _, err := second.PublishEditor(owner.ID, slug, published.SectionVersions, "stale publish"); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale publication accepted: %v", err)
	}
	active, err := second.PublishEditor(owner.ID, slug, saved.SectionVersions, "activate full revision")
	if err != nil {
		t.Fatal(err)
	}
	data, err := first.LatestPublishedTestData(reader.ID, slug)
	if err != nil || data.Groups[0].Score != 10 || data.ProblemRevisionID != active.RevisionID {
		t.Fatalf("wrong published testdata: %v", err)
	}
	entry, err := first.HistoryDetail(owner.ID, slug, saved.RevisionID)
	if err != nil || entry.Testdata.Groups[0].Score != 10 {
		t.Fatalf("history data failed: %v", err)
	}
	publishedWrites := make(chan error, 1)
	go func() {
		for i := 0; i < 8; i++ {
			view, err := first.Editor(owner.ID, slug)
			if err != nil {
				publishedWrites <- err
				return
			}
			limit := 1000 + (i%2)*1000
			nextGroups := []DraftGroup{{Name: "Concurrent", ScoringType: "sum", Score: float64(limit / 100), Cases: []DraftCase{{Type: "traditional", Input: Asset{Text: "1"}, ExpectedOutput: Asset{Text: "2"}}}}}
			saved, err := first.PatchEditor(owner.ID, slug, EditorPatch{ExpectedRevisions: view.SectionVersions, ProblemUpdate: ProblemUpdate{TimeLimitMS: &limit, Reason: "concurrent atomic draft"}, Testdata: &EditorTestdata{Groups: nextGroups}})
			if err != nil {
				publishedWrites <- err
				return
			}
			if _, err := first.PublishEditor(owner.ID, slug, saved.SectionVersions, "concurrent atomic publication"); err != nil {
				publishedWrites <- err
				return
			}
		}
		publishedWrites <- nil
	}()
	for i := 0; i < 30; i++ {
		detail, dataset, err := second.PublishedInputs(reader.ID, slug)
		if err != nil {
			t.Fatal(err)
		}
		detail, ready := PublishedDetail(detail)
		if !ready || dataset.ProblemRevisionID != detail.CurrentRevisionID || float64(detail.CurrentRevision.TimeLimitMS) != dataset.Groups[0].Score*100 {
			t.Fatal("judging read configuration and testdata from different publications")
		}
	}
	if err := <-publishedWrites; err != nil {
		t.Fatal(err)
	}
	if _, err := database.DB.Exec(`UPDATE problem.problems SET owner_id=$2 WHERE id=$1`, created.ID, reader.ID); err == nil {
		t.Fatal("database allowed owner replacement")
	}
	acl, err := first.ACL(owner.ID, slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.BatchGrants(owner.ID, slug, BatchGrantInput{ExpectedRevision: acl.RevisionNo, Subjects: []GrantSubject{{SubjectUser, reader.ID}}, Permissions: []Permission{PermissionView}, Effect: "deny", Reason: "deny explicitly"}); err != nil {
		t.Fatal(err)
	}
	if second.Can(reader.ID, slug, PermissionView) || !second.ExplicitlyDenied(reader.ID, slug) {
		t.Fatal("another instance did not see committed denial")
	}
	if _, _, err := second.ListProblemPage(reader.ID, ListFilter{Scope: "public"}, 1, 50); err != nil {
		t.Fatal(err)
	}

	if err := accounts.SetRole(bootstrap.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	team, err := domains.CreateTeam(bootstrap.ID, teamModel.TeamInput{Name: "ACL SQL team", JoinType: teamModel.JoinClosed})
	if err != nil {
		t.Fatal(err)
	}
	privateSlug := "roles-" + uuid.NewString()
	if _, err := first.CreateProblem(owner.ID, ProblemInput{Slug: privateSlug, TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Private"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.PublishEditor(owner.ID, privateSlug, SectionVersions{Statement: 1, Config: 1, Testdata: 1}, "publish private"); err != nil {
		t.Fatal(err)
	}
	change := func(subject GrantSubject, permission Permission, effect string, expiry *time.Time, roles ...teamModel.Role) {
		t.Helper()
		acl, err := first.ACL(owner.ID, privateSlug)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := first.BatchGrants(owner.ID, privateSlug, BatchGrantInput{ExpectedRevision: acl.RevisionNo, Subjects: []GrantSubject{subject}, Permissions: []Permission{permission}, Effect: effect, TeamRoles: roles, ExpiresAt: expiry, Reason: "SQL authorization boundary"}); err != nil {
			t.Fatal(err)
		}
	}
	change(GrantSubject{SubjectTeam, team.ID}, PermissionEdit, "allow", nil, teamModel.RoleAdmin)
	if err := domains.ChangeMemberRole(bootstrap.ID, team.ID, reader.ID, teamModel.RoleMember); err != nil {
		t.Fatal(err)
	}
	if second.Can(reader.ID, privateSlug, PermissionView) {
		t.Fatal("role-restricted grant matched a member")
	}
	if err := domains.ChangeMemberRole(bootstrap.ID, team.ID, reader.ID, teamModel.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if !second.Can(reader.ID, privateSlug, PermissionEdit) || !second.Can(reader.ID, privateSlug, PermissionView) || second.Can(reader.ID, privateSlug, PermissionManage) {
		t.Fatal("current domain role did not grant editing only")
	}
	change(GrantSubject{SubjectUser, reader.ID}, PermissionEdit, "deny", nil)
	if second.Can(reader.ID, privateSlug, PermissionEdit) || !second.Can(reader.ID, privateSlug, PermissionView) {
		t.Fatal("edit denial must preserve view")
	}
	change(GrantSubject{SubjectUser, reader.ID}, PermissionView, "deny", nil)
	if second.Can(reader.ID, privateSlug, PermissionView) {
		t.Fatal("personal view denial lost to domain edit allow")
	}
	change(GrantSubject{SubjectUser, reader.ID}, PermissionView, "allow", nil)
	if err := domains.RemoveMember(bootstrap.ID, team.ID, reader.ID, "remove collaborator", false); err != nil {
		t.Fatal(err)
	}
	// Removing membership immediately removes domain-derived access. Remove the
	// direct view override as well, using the versioned batch revocation path.
	currentACL, _ := first.ACL(owner.ID, privateSlug)
	var revoke []uuid.UUID
	for _, grant := range currentACL.Items {
		if grant.Subject == SubjectUser {
			revoke = append(revoke, grant.ID)
		}
	}
	if _, err := first.BatchGrants(owner.ID, privateSlug, BatchGrantInput{ExpectedRevision: currentACL.RevisionNo, RevokeIDs: revoke, Reason: "remove direct overrides"}); err != nil {
		t.Fatal(err)
	}
	if second.Can(reader.ID, privateSlug, PermissionView) {
		t.Fatal("revoked membership or direct ACL retained authority")
	}
	until := time.Now().Add(time.Second)
	change(GrantSubject{SubjectUser, reader.ID}, PermissionEdit, "allow", &until)
	if !second.Can(reader.ID, privateSlug, PermissionEdit) {
		t.Fatal("unexpired grant did not apply")
	}
	time.Sleep(time.Until(until) + 10*time.Millisecond)
	if second.Can(reader.ID, privateSlug, PermissionView) {
		t.Fatal("expired edit grant retained view")
	}
	// Resource restoration preserves the pre-deletion draft and the separate
	// publication pointer. It must not publish otherwise unsaved content.
	beforeDeletion, err := first.Editor(owner.ID, privateSlug)
	if err != nil {
		t.Fatal(err)
	}
	pendingTitle := []LocalizedContent{{Branch: "Default", Title: "Unpublished before deletion"}}
	if _, err := first.PatchEditor(owner.ID, privateSlug, EditorPatch{ExpectedRevisions: beforeDeletion.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &pendingTitle, Reason: "pending draft"}}); err != nil {
		t.Fatal(err)
	}
	deletedResult, err := first.DeleteProblemWithResult(owner.ID, privateSlug, "archive draft")
	if err != nil {
		t.Fatal(err)
	}
	privateSlug = deletedResult.ArchivedSlug
	deleted, count, err := first.AdminProblemTrashPage(bootstrap.ID, "en-US", privateSlug, 1, 1)
	if err != nil || count != 1 || len(deleted) != 1 || deleted[0].Title != pendingTitle[0].Title {
		t.Fatal("SQL recycle bin lost draft title or pagination", err)
	}
	if _, err := first.RestoreProblem(owner.ID, privateSlug, "restore resource"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("owner restored deleted problem: %v", err)
	}
	if _, err := first.RestoreProblem(bootstrap.ID, privateSlug, "restore resource"); err != nil {
		t.Fatal(err)
	}
	restored, err := second.Editor(owner.ID, privateSlug)
	if err != nil || restored.CurrentRevision.State != StateDraft || restored.CurrentRevision.Branches[0].Title != pendingTitle[0].Title || restored.PublishedRevisionID != beforeDeletion.PublishedRevisionID {
		t.Fatal("restoration published content or discarded draft", err)
	}
	operations, err := second.History(owner.ID, privateSlug, "", 1, 20)
	if err != nil || len(operations.Items) < 2 || operations.Items[0].Action != "restore_problem" || operations.Items[1].Action != "delete" {
		t.Fatal("resource lifecycle operations were grouped into unrelated edits", err)
	}
	change(GrantSubject{SubjectSitewide, uuid.Nil}, PermissionView, "deny", nil)
	if !second.Can(owner.ID, privateSlug, PermissionManage) || !second.Can(bootstrap.ID, privateSlug, PermissionEdit) {
		t.Fatal("root denial removed author/admin authority")
	}
}

func TestSQLRegistrationClosureOrdersInflightCreation(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with the isolated LIVE_DATABASE_URL fixture")
	}
	database, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.DB.Close()
	open := func() *auth.Service {
		s := auth.New("registration-ci-access", "registration-ci-refresh", time.Minute, 30*24*time.Hour)
		if err := s.UseDatabase(database.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	first, second := open(), open()
	admin, token, err := first.Register(uuid.NewString()+"@registration.example", "password1234", "Settings owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := first.SetRole(admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	_, token, err = first.Login(admin.Email, "password1234")
	if err != nil {
		t.Fatal(err)
	}
	token = first.NewRefreshToken(admin)
	before := first.LoginSettings()
	// Hold only the account-creation lock: a request can pass its initial gate
	// and hash its password, while settings can still close registration.
	gate, err := database.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	if _, err := gate.Exec(`SELECT pg_advisory_xact_lock(742101)`); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		_, _, err := second.Register(uuid.NewString()+"@inflight.example", "password1234", "Inflight")
		finished <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting bool
		if err := database.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND objid=742101 AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("creation did not reach transaction lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
	closed, err := first.UpdateLoginSettings(admin.ID, auth.LoginSettingsInput{ExpectedRevision: before.RevisionNo, PersistenceDays: before.PersistenceDays, RegistrationEnabled: false, Reason: "close during account creation"})
	if err != nil {
		t.Fatal(err)
	}
	if second.RegistrationEnabled() {
		t.Fatal("another instance retained the old switch")
	}
	var settingsRows int
	if err := database.DB.QueryRow(`SELECT count(*) FROM auth.login_settings`).Scan(&settingsRows); err != nil || settingsRows != 1 {
		t.Fatalf("login settings rows after closure=%d, err=%v", settingsRows, err)
	}
	if err := gate.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; !errors.Is(err, auth.ErrRegistrationClosed) {
		t.Fatal("inflight account committed after closure", err)
	}
	user, refresh, err := second.RotateRefreshToken(token)
	if err != nil || user.ID != admin.ID || refresh == "" {
		t.Fatal("closing registration broke an existing session", err)
	}
	if _, err := first.UpdateLoginSettings(admin.ID, auth.LoginSettingsInput{ExpectedRevision: closed.RevisionNo, PersistenceDays: before.PersistenceDays, RegistrationEnabled: before.RegistrationEnabled, Reason: "restore registration"}); err != nil {
		t.Fatal(err)
	}
	if !second.RegistrationEnabled() {
		t.Fatal("settings update did not become effective")
	}
	if err := database.DB.QueryRow(`SELECT count(*) FROM auth.login_settings`).Scan(&settingsRows); err != nil || settingsRows != 1 {
		t.Fatalf("login settings rows after restore=%d, err=%v", settingsRows, err)
	}
}
