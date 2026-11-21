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

func TestSQLProblemTestdataDownloadPolicyPersistenceAndACLHistory(t *testing.T) {
	dsn := os.Getenv("UNIFIED_MODEL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated current-schema database")
	}
	database, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.DB.Close()
	accounts := auth.New("isolated-policy-access", "isolated-policy-refresh", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	register := func(name string) auth.User {
		t.Helper()
		user, _, err := accounts.Register(uuid.NewString()+"@policy.example", "password1234", name)
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	owner, reader, stranger := register("Policy Owner"), register("Policy Reader"), register("Policy Stranger")
	domains := teamModel.NewService(accounts)
	if err := domains.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	open := func() *Service {
		t.Helper()
		s := NewService(sqlWorkspaceIdentities{accounts, domains})
		if err := s.UseDatabase(database.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	first, second := open(), open()
	slug := "testdata-policy-" + uuid.NewString()
	_, err = first.CreateProblem(owner.ID, ProblemInput{Slug: slug, TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Policy"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144, Grants: []GrantInput{{Subject: SubjectUser, SubjectID: reader.ID, Permission: PermissionView, Effect: EffectAllow}}})
	if err != nil {
		t.Fatal(err)
	}
	initial, err := second.ACL(owner.ID, slug)
	if err != nil || initial.TestdataDownloadsEnabled {
		t.Fatalf("initial policy should be disabled: %+v %v", initial, err)
	}
	if second.CanDownloadSubmissionTestdata(reader.ID, slug) {
		t.Fatal("viewer downloaded with default-off setting")
	}
	enabled, err := first.SetTestdataDownloadsEnabled(owner.ID, slug, initial.RevisionNo, true, "allow accessible submission testcase downloads")
	if err != nil || !enabled.TestdataDownloadsEnabled {
		t.Fatalf("enable setting: %+v %v", enabled, err)
	}
	var persistedReason string
	var persistedEnabled bool
	if err = database.DB.QueryRow(`SELECT reason,testdata_downloads_enabled FROM problem.acl_revisions WHERE problem_id=(SELECT id FROM problem.problems WHERE slug=$1) AND id=$2`, slug, enabled.ID).Scan(&persistedReason, &persistedEnabled); err != nil {
		t.Fatal(err)
	}
	if persistedReason != "allow accessible submission testcase downloads" || !persistedEnabled {
		t.Fatalf("immutable ACL revision did not persist setting: reason=%q enabled=%v", persistedReason, persistedEnabled)
	}
	if _, err = second.SetTestdataDownloadsEnabled(owner.ID, slug, initial.RevisionNo, false, "stale update"); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale ACL setting should conflict: %v", err)
	}
	if !second.CanDownloadSubmissionTestdata(reader.ID, slug) {
		t.Fatal("SQL permission did not observe current enabled setting")
	}
	if second.CanDownloadSubmissionTestdata(stranger.ID, slug) {
		t.Fatal("policy bypassed problem View authorization")
	}
	history, total, err := second.ACLHistory(owner.ID, slug, 1, 20)
	if err != nil || total != 2 || len(history) != 2 || !history[0].TestdataDownloadsEnabled || history[1].TestdataDownloadsEnabled {
		t.Fatalf("ACL history omitted setting: total=%d revisions=%+v err=%v", total, history, err)
	}
	if _, err = first.BatchGrants(owner.ID, slug, BatchGrantInput{ExpectedRevision: enabled.RevisionNo, Subjects: []GrantSubject{{Kind: SubjectUser, ID: stranger.ID}}, Permissions: []Permission{PermissionView}, Effect: "allow", Reason: "add another viewer"}); err != nil {
		t.Fatal(err)
	}
	current, err := second.ACL(owner.ID, slug)
	if err != nil || !current.TestdataDownloadsEnabled {
		t.Fatalf("grant edit lost setting: %+v %v", current, err)
	}
	branches := []LocalizedContent{{Branch: "Default", Title: "Updated"}}
	editor, err := second.Editor(owner.ID, slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = second.PatchEditor(owner.ID, slug, EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: ProblemUpdate{Branches: &branches, Reason: "edit content"}}); err != nil {
		t.Fatal(err)
	}
	current, err = first.ACL(owner.ID, slug)
	if err != nil || !current.TestdataDownloadsEnabled {
		t.Fatalf("content edit lost setting: %+v %v", current, err)
	}
	if _, err = first.RestoreACL(owner.ID, slug, initial.ID, current.RevisionNo, "restore disabled testdata policy"); err != nil {
		t.Fatal(err)
	}
	current, err = second.ACL(owner.ID, slug)
	if err != nil || current.TestdataDownloadsEnabled || second.CanDownloadSubmissionTestdata(reader.ID, slug) {
		t.Fatalf("ACL restore did not restore old setting: %+v %v", current, err)
	}
}
