package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/store"
)

func TestInitializeSharingDryRunAndIdempotency(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	t.Setenv("DATABASE_URL", dsn)
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	ids := []uuid.UUID{}
	for _, temporary := range []bool{false, true} {
		id, revision, owner := uuid.New(), uuid.New(), uuid.New()
		ids = append(ids, id)
		raw, _ := json.Marshal(map[string]any{"submission": map[string]any{"id": id, "userId": owner, "temporary": temporary, "currentRevisionId": revision, "createdAt": time.Now().UTC()}, "source": "int main(){}"})
		if _, err = db.DB.Exec(`INSERT INTO judge.submissions(parent_id,id,data)VALUES('',$1,$2)`, id.String(), raw); err != nil {
			t.Fatal(err)
		}
		raw, _ = json.Marshal(map[string]any{"revision": map[string]any{"id": revision, "isOpenSource": true}})
		if _, err = db.DB.Exec(`INSERT INTO judge.revisions(parent_id,id,data)VALUES($1,$2,$3)`, id.String(), revision.String(), raw); err != nil {
			t.Fatal(err)
		}
	}
	if err = run(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	var before bool
	if err = db.DB.QueryRow(`SELECT data->'submission' ? 'sharing' FROM judge.submissions WHERE id=$1`, ids[0].String()).Scan(&before); err != nil || before {
		t.Fatal("dry run wrote business state", err)
	}
	for range 2 {
		if err = run(t.Context(), true); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range ids {
		var raw []byte
		var historyCount int
		var source string
		if err = db.DB.QueryRow(`SELECT data->'submission'->'sharing',jsonb_array_length(data->'sharingHistory'),data->>'source' FROM judge.submissions WHERE id=$1`, id.String()).Scan(&raw, &historyCount, &source); err != nil {
			t.Fatal(err)
		}
		var sharing judge.SubmissionSharing
		if err = json.Unmarshal(raw, &sharing); err != nil {
			t.Fatal(err)
		}
		if sharing.Version != 1 || sharing.IsPublic != (i == 0) || sharing.IsOpenSource != (i == 0) || historyCount != 1 || source != "int main(){}" {
			t.Fatal("privacy/source/idempotency changed", i, sharing, historyCount)
		}
		var changes int
		if err = db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name='judge.submissions' AND entity_id=$1`, id.String()).Scan(&changes); err != nil || changes != 1 {
			t.Fatal("initialization lost or duplicated audit", changes, err)
		}
	}
}
