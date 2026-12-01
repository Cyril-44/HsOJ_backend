package integration

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/problem"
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
	accounts := auth.New("translation-config-a", "translation-config-r", time.Minute, time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	actorUser, _, err := accounts.Register(uuid.NewString()+"@example.test", "password1234", "translation actor")
	if err != nil {
		t.Fatal(err)
	}
	otherUser, _, err := accounts.Register(uuid.NewString()+"@example.test", "password1234", "other translation actor")
	if err != nil {
		t.Fatal(err)
	}
	problemService := problem.NewService()
	if err := problemService.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	problemSlug := "sql-translate-" + uuid.NewString()
	created, err := problemService.CreateProblem(actorUser.ID, problem.ProblemInput{Slug: problemSlug, TypeCode: "traditional", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "SQL translation fixture"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	// Close workers before installing config so this tests queue persistence
	// without invoking a real provider or changing a problem.
	open := func() *translate.Translator {
		service := translate.NewDatabase(db.DB, 1, func(context.Context, translate.Job) error { return nil }, nil)
		service.Close()
		return service
	}
	first, second := open(), open()
	actor := actorUser.ID
	createdTaskIDs := []uuid.UUID{}
	defer func() {
		for _, id := range createdTaskIDs {
			_, _ = first.Cancel(id, actor)
		}
	}()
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
	task, err := first.EnqueueForProblem(created.ID, problemSlug, "en-US", "zh-CN", actor)
	if err != nil {
		t.Fatal(err)
	}
	createdTaskIDs = append(createdTaskIDs, task.ID)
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
	createdTaskIDs = append(createdTaskIDs, retry.ID)
	if old, ok := first.Task(task.ID); !ok || old.Status != translate.StatusFailed {
		t.Fatal("retry erased task history")
	}
	if count := second.CountRecentByActor(actor, time.Hour); count != 2 {
		t.Fatalf("task count=%d", count)
	}

	// The requester list is bounded to the immutable problem ID and actor;
	// same-slug tasks for another identity and old slug-only rows stay out.
	otherIdentity, err := problemService.CreateProblem(actorUser.ID, problem.ProblemInput{Slug: problemSlug + "-other", TypeCode: "traditional", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Other identity"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []struct {
		pid, actor uuid.UUID
		slug       string
	}{
		{created.ID, otherUser.ID, problemSlug},
		{otherIdentity.ID, actor, problemSlug + "-other"},
	} {
		queued, err := first.EnqueueForProblem(input.pid, input.slug, "en-US", "zh-CN", input.actor)
		if err != nil {
			t.Fatal(err)
		}
		createdTaskIDs = append(createdTaskIDs, queued.ID)
	}
	legacyID := uuid.New()
	legacy, _ := json.Marshal(map[string]any{"task": map[string]any{
		"id": legacyID, "problemSlug": problemSlug, "sourceBranch": "en-US", "targetLocale": "zh-CN",
		"actor": actor, "status": "pending", "createdAt": time.Now().UTC(),
	}})
	if _, err := db.DB.Exec(`INSERT INTO translate.tasks(parent_id,id,data) VALUES('', $1, $2::jsonb)`, legacyID.String(), string(legacy)); err != nil {
		t.Fatal(err)
	}
	createdTaskIDs = append(createdTaskIDs, legacyID)
	items := first.TasksForProblem(created.ID, actor)
	if len(items) != 2 {
		t.Fatalf("requester/problem list returned %d tasks, want 2: %+v", len(items), items)
	}
	for _, item := range items {
		if item.ProblemID != created.ID || item.Actor != actor || item.ID == legacyID {
			t.Fatalf("list included a legacy or foreign task: %+v", item)
		}
		current, ok := second.TaskWithPosition(item.ID)
		if !ok || current.QueuePosition != item.QueuePosition || (item.Status == translate.StatusPending && current.QueuePosition < 1) {
			t.Fatalf("list FIFO position differs from single-task poll: listed=%+v polled=%+v", item, current)
		}
	}
	if other := first.TasksForProblem(created.ID, otherUser.ID); len(other) != 1 {
		t.Fatalf("other actor problem list=%d, want 1", len(other))
	}
}
