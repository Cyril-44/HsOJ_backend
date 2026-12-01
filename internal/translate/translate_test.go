package translate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/ci/testutil"
	"hsoj/internal/problem"
)

// blocked gates worker progress so pending-queue positions are observable.
type blocked struct {
	release chan struct{}
	started chan struct{}
	applied atomic.Int32
}

// newTranslatorWithGate builds a one-worker translator whose LLM calls hit a
// local stub server (buildJob performs real HTTP otherwise) and whose apply
// callback blocks on the gate until the test releases it.
func newTranslatorWithGate(t *testing.T) (*Translator, *blocked) {
	t.Helper()
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := testutil.TranslationReply(w, r, "译"); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(llm.Close)
	gate := &blocked{release: make(chan struct{}), started: make(chan struct{}, 16)}
	tr := New(1,
		func(ctx context.Context, job Job) error {
			gate.started <- struct{}{}
			<-gate.release
			gate.applied.Add(1)
			return nil
		},
		func(ctx context.Context, task *Task) (Job, error) {
			return Job{Content: problem.LocalizedContent{Title: "t", StatementMode: "custom", Sections: []problem.StatementSection{{Type: "markdown", Title: "s", Markdown: "m"}}}}, nil
		},
	)
	t.Cleanup(tr.Close)
	tr.SetConfig(Config{Provider: "openai", BaseURL: llm.URL, Model: "m", APIKey: "k"})
	return tr, gate
}

func TestEnqueueUsesSourceBranchAndAllowsRetranslation(t *testing.T) {
	tr, gate := newTranslatorWithGate(t)
	defer close(gate.release)

	first, err := tr.Enqueue("p1", "中文", "en-US", uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if first.SourceBranch != "中文" {
		t.Fatalf("source branch not recorded: %+v", first)
	}
	// Re-translation is unrestricted: same direction, same source, again.
	if _, err := tr.Enqueue("p1", "中文", "en-US", first.Actor); err != nil {
		t.Fatalf("re-translation rejected: %v", err)
	}
	// Same-language refinement is equally legal.
	if _, err := tr.Enqueue("p1", "中文", "zh-CN", first.Actor); err != nil {
		t.Fatalf("same-language translation rejected: %v", err)
	}
}

func TestCountRecentByActorWindow(t *testing.T) {
	tr, gate := newTranslatorWithGate(t)
	defer close(gate.release)
	actor := uuid.New()

	// Park one running task so nothing finishes and timestamps stay put.
	if _, err := tr.Enqueue("p1", "", "en-US", actor); err != nil {
		t.Fatal(err)
	}
	<-gate.started

	for i := 0; i < 2; i++ {
		if _, err := tr.Enqueue("p2", "", "en-US", actor); err != nil {
			t.Fatal(err)
		}
	}
	if got := tr.CountRecentByActor(actor, time.Hour); got != 3 {
		t.Fatalf("recent count = %d, want 3", got)
	}
	if got := tr.CountRecentByActor(uuid.New(), time.Hour); got != 0 {
		t.Fatalf("other actor count = %d, want 0", got)
	}

	// Age everything beyond the window by backdating creation.
	tr.mu.Lock()
	for _, task := range tr.tasks {
		task.CreatedAt = task.CreatedAt.Add(-2 * time.Hour)
	}
	tr.mu.Unlock()
	if got := tr.CountRecentByActor(actor, time.Hour); got != 0 {
		t.Fatalf("windowed count = %d, want 0", got)
	}
}

func TestSnapshotQueuePositions(t *testing.T) {
	tr, gate := newTranslatorWithGate(t)
	defer close(gate.release)
	actor := uuid.New()

	first, _ := tr.Enqueue("p1", "", "en-US", actor)
	<-gate.started // first is running; the rest pile up behind it
	second, _ := tr.Enqueue("p2", "", "en-US", actor)
	third, _ := tr.Enqueue("p3", "", "en-US", actor)

	snapshot := tr.Snapshot()
	byID := map[uuid.UUID]TaskView{}
	for _, view := range snapshot {
		byID[view.ID] = view
	}
	if byID[first.ID].Status != StatusRunning || byID[first.ID].QueuePosition != 0 {
		t.Fatalf("running task has queue data: %+v", byID[first.ID])
	}
	if byID[second.ID].QueuePosition != 1 || byID[third.ID].QueuePosition != 2 {
		t.Fatalf("queue positions wrong: second=%d third=%d",
			byID[second.ID].QueuePosition, byID[third.ID].QueuePosition)
	}
	// Newest first.
	if snapshot[0].ID != third.ID {
		t.Fatalf("snapshot not newest-first: %+v", snapshot[0].Task)
	}
}

func TestTasksForProblemIsActorScopedAndUsesGlobalQueuePositions(t *testing.T) {
	tr, gate := newTranslatorWithGate(t)
	defer close(gate.release)
	problemID, actor, other := uuid.New(), uuid.New(), uuid.New()
	first, err := tr.EnqueueForProblem(problemID, "stable-slug", "", "en-US", actor)
	if err != nil {
		t.Fatal(err)
	}
	<-gate.started
	second, err := tr.EnqueueForProblem(problemID, "stable-slug", "", "en-US", actor)
	if err != nil {
		t.Fatal(err)
	}
	third, err := tr.EnqueueForProblem(problemID, "stable-slug", "", "en-US", other)
	if err != nil {
		t.Fatal(err)
	}
	otherProblem, err := tr.EnqueueForProblem(uuid.New(), "stable-slug", "", "en-US", actor)
	if err != nil {
		t.Fatal(err)
	}
	legacy := &Task{ID: uuid.New(), ProblemSlug: "stable-slug", Actor: actor, Status: StatusDone, CreatedAt: time.Now().UTC()}
	tr.mu.Lock()
	tr.tasks[legacy.ID] = legacy
	tr.mu.Unlock()

	items := tr.TasksForProblem(problemID, actor)
	if len(items) != 2 {
		t.Fatalf("actor task count=%d, want 2", len(items))
	}
	got := map[uuid.UUID]TaskView{}
	for _, item := range items {
		got[item.ID] = item
	}
	if got[first.ID].ProblemID != problemID || got[second.ID].ProblemID != problemID || got[third.ID].ID != uuid.Nil || got[otherProblem.ID].ID != uuid.Nil || got[legacy.ID].ID != uuid.Nil {
		t.Fatalf("problem/actor filtering failed: %+v", items)
	}
	if got[first.ID].QueuePosition != 0 || got[second.ID].QueuePosition != 1 {
		t.Fatalf("queue position must match global FIFO: first=%d second=%d", got[first.ID].QueuePosition, got[second.ID].QueuePosition)
	}
}

func TestConcurrentWorkersBoundedByThree(t *testing.T) {
	var running, maxRunning atomic.Int32
	var mu sync.Mutex
	started := make(chan struct{}, 16)
	release := make(chan struct{})
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := testutil.TranslationReply(w, r, "译"); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(llm.Close)
	tr := New(3,
		func(ctx context.Context, job Job) error {
			current := running.Add(1)
			mu.Lock()
			if current > maxRunning.Load() {
				maxRunning.Store(current)
			}
			mu.Unlock()
			started <- struct{}{}
			<-release
			running.Add(-1)
			return nil
		},
		func(ctx context.Context, task *Task) (Job, error) {
			return Job{Content: problem.LocalizedContent{Title: "t"}}, nil
		},
	)
	defer tr.Close()
	tr.SetConfig(Config{Provider: "openai", BaseURL: llm.URL, Model: "m", APIKey: "k"})

	for i := 0; i < 6; i++ {
		if _, err := tr.Enqueue("p", "", "en-US", uuid.New()); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		<-started
	}
	time.Sleep(50 * time.Millisecond)
	if got := maxRunning.Load(); got > 3 {
		t.Fatalf("concurrency exceeded the pool: %d", got)
	}
	close(release)
}

// TestCancelAndRetry: cancel terminates a queued task; retry re-queues the
// same problem/branch/locale as a new live task.
func TestCancelAndRetry(t *testing.T) {
	tr, gate := newTranslatorWithGate(t)
	defer close(gate.release)
	actor := uuid.New()

	first, err := tr.Enqueue("p1", "中文", "en-US", actor)
	if err != nil {
		t.Fatal(err)
	}
	<-gate.started // first is running; queue a second behind it
	second, err := tr.Enqueue("p1", "中文", "en-US", actor)
	if err != nil {
		t.Fatal(err)
	}
	view, ok := tr.Cancel(second.ID, actor)
	if !ok || view.Status != StatusFailed || view.Error != "stopped by administrator" {
		t.Fatalf("cancel: %+v ok=%v", view, ok)
	}
	cancelled, ok := tr.Cancel(second.ID, actor)
	if !ok || cancelled.Status != StatusFailed {
		t.Fatalf("re-cancel must stay terminal: %+v", cancelled)
	}
	retried, err := tr.Retry(second.ID, actor)
	if err != nil {
		t.Fatal(err)
	}
	if retried.ProblemSlug != "p1" || retried.SourceBranch != "中文" || retried.TargetLocale != "en-US" ||
		retried.Status != StatusPending || retried.QueuePosition != 1 {
		t.Fatalf("retry view: %+v", retried)
	}
	if old, ok := tr.Task(second.ID); !ok || old.Status != StatusFailed {
		t.Fatal("retry must preserve the original task history")
	}
	if _, ok := tr.Task(first.ID); !ok {
		t.Fatal("unrelated running task must survive")
	}
}

// TestCodexProviderSubprocess: a fake `codex` on PATH must receive the full
// prompt on stdin and its stdout becomes the translation.
func TestCodexProviderSubprocess(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\ncat > /tmp/hsoj-codex-stdin-test\nprintf '%s' '{\"fields\":[{\"id\":\"title\",\"text\":\"中文标题\"},{\"id\":\"sections.0.title\",\"text\":\"题面\"},{\"id\":\"sections.0.markdown\",\"text\":\"给定一个整数 $n$。\"}]}'\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("HTTP provider must not be called for codex tasks")
	}))
	defer llm.Close()
	tr, gate := newTranslatorWithGate(t)
	tr.SetConfig(Config{Provider: ProviderCodex, BaseURL: llm.URL, Model: "gpt-6-luna", APIKey: "k"})
	if _, err := tr.Enqueue("p1", "English", "zh-CN", uuid.New()); err != nil {
		t.Fatal(err)
	}
	<-gate.started
	close(gate.release)
	deadline := time.Now().Add(20 * time.Second)
	for {
		snapshot := tr.Snapshot()
		if len(snapshot) > 0 && snapshot[0].Status == StatusDone {
			break
		}
		if len(snapshot) > 0 && snapshot[0].Status == StatusFailed {
			t.Fatalf("codex task failed: %s", snapshot[0].Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("codex task did not finish")
		}
		time.Sleep(100 * time.Millisecond)
	}
	stdinData, err := os.ReadFile("/tmp/hsoj-codex-stdin-test")
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(stdinData)
	if !strings.Contains(prompt, "OI_PROBLEM_SOURCE_") || !strings.Contains(prompt, "给定……") {
		t.Fatalf("stdin must carry the house prompt with source delimiters: %.200s", prompt)
	}
}
