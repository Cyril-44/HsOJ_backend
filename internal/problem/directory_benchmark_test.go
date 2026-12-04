package problem

import (
	"encoding/json"
	"github.com/google/uuid"
	"hsoj/internal/store"
	"os"
	"testing"
	"time"
)

// Optional read-only profiling against an explicitly selected database.
// No bootstrap, fixture insertion or other business mutation runs here.
func TestDirectoryReadQueryPlan(t *testing.T) {
	url := os.Getenv("READ_BENCH_DATABASE_URL")
	if url == "" {
		t.Skip("set READ_BENCH_DATABASE_URL for read-only profiling")
	}
	db, err := store.Open(url)
	if err != nil {
		t.Fatal("profile database unavailable")
	}
	defer db.DB.Close()
	service := NewService(adminIdentityDirectory{})
	service.db = db.DB
	var bank uuid.UUID
	if err := db.DB.QueryRow(`SELECT data->'problem'->>'bankId' FROM problem.problems WHERE deleted_at IS NULL AND data->'problem'->>'deletedAt' IS NULL GROUP BY 1 ORDER BY count(*) DESC LIMIT 1`).Scan(&bank); err != nil {
		t.Fatal(err)
	}
	query, args, err := service.directoryVisible(uuid.New(), ListFilter{TeamID: &uuid.Nil, BankID: bank}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := db.DB.QueryRow(`EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) `+query+` SELECT count(*) FROM visible`, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plan any
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	var visit func(any)
	visit = func(v any) {
		switch value := v.(type) {
		case []any:
			for _, item := range value {
				visit(item)
			}
		case map[string]any:
			if value["Node Type"] != nil {
				t.Logf("%v table=%v rows=%v loops=%v total_ms=%v", value["Node Type"], value["Relation Name"], value["Actual Rows"], value["Actual Loops"], value["Actual Total Time"])
			}
			if value["Execution Time"] != nil {
				t.Logf("execution_ms=%v planning_ms=%v", value["Execution Time"], value["Planning Time"])
			}
			visit(value["Plan"])
			visit(value["Plans"])
		}
	}
	visit(plan)
	for i := 0; i < 3; i++ {
		start := time.Now()
		items, total, err := service.ListProblemPage(uuid.New(), ListFilter{TeamID: &uuid.Nil, BankID: bank}, 1, 50)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("complete_page_ms=%.2f count=%d total=%d", float64(time.Since(start).Microseconds())/1000, len(items), total)
	}

}
