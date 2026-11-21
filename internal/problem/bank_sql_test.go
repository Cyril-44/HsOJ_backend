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
	var updatedRaw []byte
	var updatedAt time.Time
	if err := database.DB.QueryRow(`SELECT data,updated_at FROM problem.banks WHERE id=$1 AND deleted_at IS NULL`, created.ID.String()).Scan(&updatedRaw, &updatedAt); err != nil {
		t.Fatal(err)
	}
	var updated Bank
	if err := json.Unmarshal(updatedRaw, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.DisplayName != newName || updated.IsEnabled {
		t.Fatalf("unexpected current bank state: %#v", updated)
	}
	var linked string
	if err := database.DB.QueryRow(`SELECT bank_id FROM problem.problems WHERE id=$1`, problem.ID).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if linked != created.ID.String() {
		t.Fatalf("bank update changed problem linkage: %s", linked)
	}
	if _, err := service.UpdateBank(admin.ID, created.ID, BankUpdateInput{DisplayName: &newName, IsEnabled: &disabled, Reason: "repeat unchanged values"}); err != nil {
		t.Fatal(err)
	}
	var unchangedAt time.Time
	if err := database.DB.QueryRow(`SELECT updated_at FROM problem.banks WHERE id=$1 AND deleted_at IS NULL`, created.ID.String()).Scan(&unchangedAt); err != nil {
		t.Fatal(err)
	}
	if !unchangedAt.Equal(updatedAt) {
		t.Fatalf("no-op update rewrote current state timestamp: before=%s after=%s", updatedAt, unchangedAt)
	}
}
