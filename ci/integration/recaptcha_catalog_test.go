package integration

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"hsoj/internal/recaptcha"
	"hsoj/internal/store"
)

func TestSQLRecaptchaOldCatalogSaveAndRestore(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	ctx := context.Background()
	service := recaptcha.New(db.DB)
	before, err := service.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// These IDs existed in older catalog revisions and have since been retired.
	// Preserve both explicit false and true choices in the historical JSON.
	oldEnabled := map[string]bool{
		"login":             true,
		"register":          false,
		"submission_create": true,
		"problem_branches":  true,
		"testdata_edit":     false,
	}
	oldID := uuid.New()
	oldRevisionNo := before.RevisionNo + 1
	oldJSON, err := json.Marshal(oldEnabled)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.DB.ExecContext(ctx, `INSERT INTO auth.recaptcha_settings(id,revision_no,enabled,changed_by,reason) VALUES($1,$2,$3,$4,'pre-catalog fixture')`, oldID, oldRevisionNo, oldJSON, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	var immutableBefore []byte
	if err = db.DB.QueryRowContext(ctx, `SELECT enabled FROM auth.recaptcha_settings WHERE id=$1`, oldID).Scan(&immutableBefore); err != nil {
		t.Fatal(err)
	}

	current, err := service.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if current.ID != oldID || len(current.Enabled) != len(recaptcha.Catalog) {
		t.Fatalf("current revision projection: id=%s keys=%d catalog=%d", current.ID, len(current.Enabled), len(recaptcha.Catalog))
	}
	history, err := service.History(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var historical recaptcha.Revision
	for _, revision := range history {
		if revision.ID == oldID {
			historical = revision
			break
		}
	}
	if historical.ID != oldID || !reflect.DeepEqual(historical.Enabled, oldEnabled) {
		t.Fatalf("immutable history lost original retired selections: %+v", historical.Enabled)
	}
	if !current.Enabled["login"] || current.Enabled["register"] || !current.Enabled["submission_create"] || current.Enabled["file_share_download"] != recaptcha.Defaults()["file_share_download"] {
		t.Fatalf("projection lost explicit state or new default: login=%v register=%v submission=%v new=%v", current.Enabled["login"], current.Enabled["register"], current.Enabled["submission_create"], current.Enabled["file_share_download"])
	}
	for _, retired := range []string{"problem_branches", "testdata_edit"} {
		if _, ok := current.Enabled[retired]; ok {
			t.Fatalf("retired operation %q survived projection", retired)
		}
	}

	actor := uuid.New()
	selection := make(map[string]bool, len(current.Enabled))
	for id, enabled := range current.Enabled {
		selection[id] = enabled
	}
	selection["register"] = true
	saved, err := service.Update(ctx, actor, selection, current.RevisionNo, "save projected catalog", nil)
	if err != nil {
		t.Fatalf("save returned current catalog: %v", err)
	}
	restored, err := service.Update(ctx, actor, nil, saved.RevisionNo, "restore old catalog revision", &oldID)
	if err != nil {
		t.Fatalf("restore old revision: %v", err)
	}
	if !restored.Enabled["login"] || restored.Enabled["register"] || !restored.Enabled["submission_create"] || restored.Enabled["file_share_download"] != recaptcha.Defaults()["file_share_download"] {
		t.Fatalf("restored current policy lost selection/default: %+v", restored.Enabled)
	}

	for _, revisionID := range []uuid.UUID{saved.ID, restored.ID} {
		var raw []byte
		if err = db.DB.QueryRowContext(ctx, `SELECT enabled FROM auth.recaptcha_settings WHERE id=$1`, revisionID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var persisted map[string]bool
		if err = json.Unmarshal(raw, &persisted); err != nil {
			t.Fatal(err)
		}
		if len(persisted) != len(recaptcha.Catalog) {
			t.Fatalf("revision %s persisted %d keys; want %d", revisionID, len(persisted), len(recaptcha.Catalog))
		}
		for id := range persisted {
			if recaptchaOperation(id) == nil {
				t.Fatalf("revision %s persisted non-catalog ID %q", revisionID, id)
			}
		}
	}
	var immutableAfter []byte
	if err = db.DB.QueryRowContext(ctx, `SELECT enabled FROM auth.recaptcha_settings WHERE id=$1`, oldID).Scan(&immutableAfter); err != nil {
		t.Fatal(err)
	}
	if string(immutableBefore) != string(immutableAfter) {
		t.Fatalf("old persisted JSON changed: before=%s after=%s", immutableBefore, immutableAfter)
	}
	history, err = service.History(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, revision := range history {
		if revision.ID == oldID && !reflect.DeepEqual(revision.Enabled, oldEnabled) {
			t.Fatalf("old history was not preserved after restore: %+v", revision.Enabled)
		}
	}
}

func recaptchaOperation(id string) *recaptcha.Operation {
	for i := range recaptcha.Catalog {
		if recaptcha.Catalog[i].ID == id {
			return &recaptcha.Catalog[i]
		}
	}
	return nil
}
