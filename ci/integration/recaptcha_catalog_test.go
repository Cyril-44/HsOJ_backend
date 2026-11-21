package integration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	contract "hsoj/api"
	"hsoj/internal/recaptcha"
	"hsoj/internal/store"
)

func TestSQLRecaptchaPolicyIsOneCASCurrentRow(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with the isolated LIVE_DATABASE_URL fixture")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	ctx := context.Background()
	var expectedRevision int
	if err := db.DB.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no), 0) FROM auth.recaptcha_settings`).Scan(&expectedRevision); err != nil {
		t.Fatal(err)
	}
	first, second := recaptcha.New(db.DB), recaptcha.New(db.DB)
	start := make(chan struct{})
	currentResult := make(chan error, 1)
	updateResult := make(chan error, 1)
	go func() {
		<-start
		_, err := first.Current(ctx)
		currentResult <- err
	}()
	go func() {
		<-start
		_, err := second.Update(ctx, uuid.New(), recaptcha.Initial().Enabled, expectedRevision, "initialize policy during update")
		updateResult <- err
	}()
	close(start)
	if err := <-currentResult; err != nil {
		t.Fatal(err)
	}
	if err := <-updateResult; err != nil {
		t.Fatal(err)
	}
	before, err := first.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.RevisionNo != expectedRevision+1 {
		t.Fatalf("concurrent initialization/update revision=%d, want %d", before.RevisionNo, expectedRevision+1)
	}
	var operationID string
	for _, operation := range contract.Catalog() {
		if operation.Captcha != nil {
			operationID = operation.OperationID
			break
		}
	}
	if operationID == "" {
		t.Fatal("catalog has no configurable operation")
	}
	flags := make(map[string]bool, len(before.Enabled))
	for id, enabled := range before.Enabled {
		flags[id] = enabled
	}
	flags[operationID] = !flags[operationID]
	actor := uuid.New()
	var saved recaptcha.Revision
	var saveMu sync.Mutex
	var successful atomic.Int32
	var wait sync.WaitGroup
	for i := 0; i < 24; i++ {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			service := first
			if i%2 == 1 {
				service = second
			}
			revision, updateErr := service.Update(ctx, actor, flags, before.RevisionNo, "integration policy update")
			if updateErr == nil {
				successful.Add(1)
				saveMu.Lock()
				saved = revision
				saveMu.Unlock()
			} else if !errors.Is(updateErr, recaptcha.ErrConflict) {
				t.Errorf("unexpected concurrent update error: %v", updateErr)
			}
		}(i)
	}
	wait.Wait()
	if successful.Load() != 1 {
		t.Fatalf("successful concurrent writes = %d, want 1", successful.Load())
	}
	read, err := second.Current(ctx)
	if err != nil || read.ID != saved.ID || read.RevisionNo != saved.RevisionNo || read.Enabled[operationID] != flags[operationID] {
		t.Fatalf("cross-instance current policy: %+v %v", read, err)
	}
	if _, err = second.Update(ctx, actor, flags, before.RevisionNo, "stale update"); !errors.Is(err, recaptcha.ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	var rows int
	if err = db.DB.QueryRowContext(ctx, `SELECT count(*) FROM auth.recaptcha_settings`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("settings rows = %d, err = %v", rows, err)
	}
	var raw []byte
	if err = db.DB.QueryRowContext(ctx, `SELECT enabled FROM auth.recaptcha_settings LIMIT 1`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored map[string]bool
	if err = json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) != len(flags) || stored[operationID] != flags[operationID] {
		t.Fatalf("persisted canonical policy: %d keys, operation=%v", len(stored), stored[operationID])
	}
}
