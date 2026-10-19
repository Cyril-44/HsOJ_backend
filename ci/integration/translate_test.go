package integration

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
	"hsoj/internal/translate"
)

func TestSQLTranslationConfigAndRetryPreserveHistory(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	// Close workers before installing config so this tests queue persistence
	// without invoking a real provider or changing a problem.
	open := func() *translate.Translator {
		service := translate.NewDatabase(db.DB, 1, func(context.Context, translate.Job) error { return nil }, nil)
		service.Close()
		return service
	}
	first, second := open(), open()
	actor := uuid.New()
	original := translate.Config{Provider: "test", BaseURL: "https://example.com/v1", Model: "fixture", APIKey: "private-provider-secret", Concurrency: 1}
	if err := first.UpdateConfig(actor, original); err != nil {
		t.Fatal(err)
	}
	masked := second.Config()
	if masked.APIKey == original.APIKey || masked.APIKey == "" {
		t.Fatal("configuration leaked provider key")
	}
	masked.Concurrency = 2
	if err := second.UpdateConfig(actor, masked); err != nil {
		t.Fatal(err)
	}
	var secret string
	if err := db.DB.QueryRow(`SELECT data->>'apiKey' FROM translate.config WHERE id='active'`).Scan(&secret); err != nil || secret != original.APIKey {
		t.Fatal("masked settings overwrote private key")
	}
	task, err := first.Enqueue("sql-translate", "zh-CN", "en-US", actor)
	if err != nil {
		t.Fatal(err)
	}
	if current, ok := second.Task(task.ID); !ok || current.Status != translate.StatusPending {
		t.Fatal("queued task hidden in service memory")
	}
	if _, ok := second.Cancel(task.ID, actor); !ok {
		t.Fatal("cancel lost task")
	}
	retry, err := open().Retry(task.ID, actor)
	if err != nil || retry.ID == task.ID {
		t.Fatal("retry failed")
	}
	if old, ok := first.Task(task.ID); !ok || old.Status != translate.StatusFailed {
		t.Fatal("retry erased task history")
	}
	if count := second.CountRecentByActor(actor, time.Hour); count != 2 {
		t.Fatalf("task count=%d", count)
	}
	var rows int
	if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name='translate.tasks' AND entity_id=$1`, task.ID.String()).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("translation history=%d err=%v", rows, err)
	}
}
