package problem

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/store"
	"hsoj/internal/team"
)

func TestSQLTransferOwnership(t *testing.T) {
	dsn := os.Getenv("UNIFIED_MODEL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated current-schema database")
	}
	database, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := database.DB
	defer db.Close()
	accounts := auth.New("isolated-owner-access", "isolated-owner-refresh", time.Minute, time.Hour)
	if err := accounts.UseDatabase(db); err != nil {
		t.Fatal(err)
	}
	registerBoundFileUser(t, accounts, "Bootstrap")
	var site uuid.UUID
	if err := db.QueryRow(`SELECT id FROM auth.users WHERE is_site_owner`).Scan(&site); err != nil {
		t.Fatal(err)
	}
	if !accounts.IsSiteOwner(site) {
		t.Fatal("missing Site Owner")
	}
	admin := registerBoundFileUser(t, accounts, "Administrator")
	if err := accounts.SetRole(admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := accounts.AdminSetPassword(admin.ID, site, "example-password", "reset"); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("another admin can reset site credentials: %v", err)
	}
	if _, err := db.Exec(`UPDATE auth.users SET is_site_owner=false WHERE id=$1`, site); err == nil {
		t.Fatal("mutable site owner")
	}
	author := registerBoundFileUser(t, accounts, "Author")
	recipient := registerBoundFileUser(t, accounts, "Recipient")
	reader := registerBoundFileUser(t, accounts, "Reader")
	domains := team.NewService(accounts)
	if err := domains.UseDatabase(db); err != nil {
		t.Fatal(err)
	}
	s := NewService(sqlWorkspaceIdentities{accounts, domains})
	if err := s.UseDatabase(db); err != nil {
		t.Fatal(err)
	}
	slug := "transfer-" + uuid.NewString()
	problem, err := s.CreateProblem(author.ID, ProblemInput{Slug: slug, TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Private"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144, Grants: []GrantInput{{Subject: SubjectUser, SubjectID: reader.ID, Permission: PermissionView, Effect: EffectAllow}}})
	if err != nil {
		t.Fatal(err)
	}
	acl, err := s.SetTestdataDownloadsEnabled(author.ID, slug, 1, true, "enable")
	if err != nil {
		t.Fatal(err)
	}
	req := TransferOwnershipInput{ExpectedProblemID: problem.ID, ExpectedOwnerID: author.ID, ExpectedRevision: &acl.RevisionNo, NewOwnerID: recipient.ID, Reason: "reassign"}
	for _, actor := range []uuid.UUID{author.ID, admin.ID, recipient.ID} {
		if _, err := s.TransferOwnership(actor, slug, req); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("non-owner: %v", err)
		}
	}
	if err := accounts.SetActive(recipient.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransferOwnership(site, slug, req); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("inactive recipient: %v", err)
	}
	if err := accounts.SetActive(recipient.ID, true); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { _, err := s.TransferOwnership(site, slug, req); results <- err }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrRevisionConflict) {
		t.Fatalf("concurrent transfers: %v, %v", first, second)
	}
	current, err := s.ACL(recipient.ID, slug)
	if err != nil || current.PreviousOwnerID == nil || *current.PreviousOwnerID != author.ID || current.NewOwnerID == nil || *current.NewOwnerID != recipient.ID || !current.TestdataDownloadsEnabled || len(current.Items) != 1 || current.Items[0].ID != acl.Items[0].ID || current.ChangedBy != site || current.RevisionNo != 3 {
		t.Fatalf("invalid transfer revision: %+v %v", current, err)
	}
	if s.Can(author.ID, slug, PermissionEdit) || !s.Can(recipient.ID, slug, PermissionManage) {
		t.Fatal("owner access stale")
	}
	restored, err := s.RestoreACL(recipient.ID, slug, acl.ID, current.RevisionNo, "restore grants")
	if err != nil || restored.NewOwnerID != nil || restored.PreviousOwnerID != nil {
		t.Fatalf("restored transfer: %+v %v", restored, err)
	}
	if _, err := db.Exec(`UPDATE problem.problems SET owner_id=$1 WHERE id=$2`, author.ID, problem.ID); err == nil {
		t.Fatal("untracked owner change allowed")
	}
	snapshot, err := s.Editor(recipient.ID, slug)
	if err != nil || snapshot.OwnerID != recipient.ID || snapshot.CurrentRevisionID != problem.CurrentRevisionID {
		t.Fatalf("restore changed author or content: %v", err)
	}
	req.ExpectedOwnerID, req.NewOwnerID, req.ExpectedRevision = recipient.ID, author.ID, &restored.RevisionNo
	if _, err := s.TransferOwnership(site, slug, req); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE problem.problems SET owner_id=$1,acl_revision_id=$2 WHERE id=$3`, recipient.ID, current.ID, problem.ID); err == nil {
		t.Fatal("old transfer replayed")
	}
	history, err := s.SectionHistory(author.ID, slug, "acl", 1, 20)
	if err != nil || history.Total != 5 {
		t.Fatalf("missing ACL history: %v %d", err, history.Total)
	}
}
