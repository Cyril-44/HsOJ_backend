package integration

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	contract "hsoj/api"
	"hsoj/internal/audit"
	"hsoj/internal/store"
)

func TestRequestAuditHistoryIsSharedCompleteAndImmutable(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with an isolated LIVE_DATABASE_URL")
	}
	first, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer first.DB.Close()
	second, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer second.DB.Close()
	operation, ok := contract.Match("POST", "/auth/register")
	if !ok {
		t.Fatal("register route missing from operation catalog")
	}
	actor := uuid.New()
	actorID := &actor
	filter := audit.RequestFilter{OperationIDs: []string{operation.OperationID}, ActorIDs: []string{actor.String()}}
	_, baseline, err := audit.QueryRequestEvents(context.Background(), second.DB, filter, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := audit.InsertRequestEvent(context.Background(), first.DB, audit.RequestEvent{
			OperationID: operation.OperationID,
			Type:        operation.Method + " " + operation.Path,
			Detail:      map[string]any{"reason": "verify history", "sequence": i},
			ActorID:     actorID,
			RequestID:   ptr(uuid.NewString()),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Exercise the SQL query path well beyond the former in-memory cap without
	// making thousands of individual network round trips.
	if _, err := first.DB.Exec(`INSERT INTO audit.request_events(id,operation_id,type,actor_id,status_code,detail,occurred_at)
		SELECT gen_random_uuid(),$1,$2,$3,200,'{}'::jsonb,now() FROM generate_series(1,20001)`, operation.OperationID, operation.Method+" "+operation.Path, actor); err != nil {
		t.Fatal(err)
	}
	items, total, err := audit.QueryRequestEvents(context.Background(), second.DB, filter, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != baseline+20006 || len(items) != 20 {
		t.Fatalf("request history truncated or not shared: total=%d page=%d baseline=%d", total, len(items), baseline)
	}
	if items[0].Type != operation.Method+" "+operation.Path || items[0].ActorID == nil || *items[0].ActorID != actor {
		t.Fatalf("request event projection: %+v", items[0])
	}
	if _, err := first.DB.Exec(`UPDATE audit.request_events SET type=type WHERE id=$1`, items[0].ID); err == nil {
		t.Fatal("database allowed request audit rewrite")
	}
	if _, err := first.DB.Exec(`DELETE FROM audit.request_events WHERE id=$1`, items[0].ID); err == nil {
		t.Fatal("database allowed request audit deletion")
	}
}

func ptr[T any](value T) *T { return &value }
