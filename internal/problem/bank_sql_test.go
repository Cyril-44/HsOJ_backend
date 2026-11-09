package problem

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/store"
)

// Runs only against a caller-provided isolated current-schema database.
func TestSQLUpdateBankAuditAndNoop(t *testing.T) {
	dsn := os.Getenv("UNIFIED_MODEL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated current-schema database")
	}
	database, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.DB.Close()
	accounts := auth.New("bank-test-access", "bank-test-refresh", time.Minute, 24*time.Hour)
	if err := accounts.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	admin, _, err := accounts.Register(uuid.NewString()+"@bank.example", "password1234", "Bank Admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.SetRole(admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	service := NewService()
	if err := service.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	created, err := service.CreateBank(admin.ID, BankInput{Slug: "audit-" + uuid.NewString()[:8], DisplayName: "Audit bank", Adapter: "builtin", Reason: "create audit bank"})
	if err != nil {
		t.Fatal(err)
	}
	problem, err := service.CreateProblem(admin.ID, ProblemInput{Slug: "bank-link-" + uuid.NewString()[:8], BankID: &created.ID, TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Bank link"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	newName := "Renamed audit bank"
	disabled := false
	if _, err := service.UpdateBank(admin.ID, created.ID, BankUpdateInput{DisplayName: &newName, IsEnabled: &disabled, Reason: "retire audit bank"}); err != nil {
		t.Fatal(err)
	}
	var beforeRaw, afterRaw []byte
	var reason string
	if err := database.DB.QueryRow(`SELECT before_data,after_data,reason FROM audit.row_history WHERE table_name='problem.banks' AND entity_id=$1 AND action='UpdateBank' ORDER BY id DESC LIMIT 1`, created.ID.String()).Scan(&beforeRaw, &afterRaw, &reason); err != nil {
		t.Fatal(err)
	}
	var before, after Bank
	if err := json.Unmarshal(beforeRaw, &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(afterRaw, &after); err != nil {
		t.Fatal(err)
	}
	if before.DisplayName != "Audit bank" || after.DisplayName != newName || after.IsEnabled || reason != "retire audit bank" {
		t.Fatalf("unexpected audit row: before=%#v after=%#v reason=%q", before, after, reason)
	}
	var linked string
	if err := database.DB.QueryRow(`SELECT bank_id FROM problem.problems WHERE id=$1`, problem.ID).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if linked != created.ID.String() {
		t.Fatalf("bank update changed problem linkage: %s", linked)
	}
	var countBefore int
	if err := database.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name='problem.banks' AND entity_id=$1 AND action='UpdateBank'`, created.ID.String()).Scan(&countBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := service.UpdateBank(admin.ID, created.ID, BankUpdateInput{DisplayName: &newName, IsEnabled: &disabled, Reason: "repeat unchanged values"}); err != nil {
		t.Fatal(err)
	}
	var countAfter int
	if err := database.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name='problem.banks' AND entity_id=$1 AND action='UpdateBank'`, created.ID.String()).Scan(&countAfter); err != nil {
		t.Fatal(err)
	}
	if countAfter != countBefore {
		t.Fatalf("no-op update appended history: before=%d after=%d", countBefore, countAfter)
	}
}
