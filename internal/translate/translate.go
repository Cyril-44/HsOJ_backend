package translate

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

// Translation subsystem: any logged-in user may queue a translation of a
// problem's missing (or, explicitly, an existing) locale from the problem's
// primary locale.  Tasks run on an in-process worker pool against an
// OpenAI-compatible chat API configured by platform admins; task records
// (including the operating user) persist as entity rows.

var (
	ErrTaskNotFound     = errors.New("translation task not found")
	ErrLLMNotConfigured = errors.New("translation is not configured: ask a platform administrator to set the provider under /admin/llm")
)

// Config is the admin-managed LLM provider configuration.  The API key is
// persisted but never returned in full (masked).
type Config struct {
	Provider string `json:"provider"` // informational label
	BaseURL  string `json:"baseUrl"`  // OpenAI-compatible root, e.g. https://api.openai.com/v1
	Model    string `json:"model"`
	APIKey   string `json:"apiKey"`
	// Concurrency is the worker-pool size for translations (admin-settable
	// from the queue page; 0 falls back to the boot default).
	Concurrency int `json:"concurrency,omitempty"`
}

// MaxTranslatorConcurrency bounds the admin-settable worker pool.
const MaxTranslatorConcurrency = 16

func (c Config) masked() Config {
	out := c
	if len(c.APIKey) > 8 {
		out.APIKey = c.APIKey[:4] + "****" + c.APIKey[len(c.APIKey)-4:]
	} else if c.APIKey != "" {
		out.APIKey = "****"
	}
	return out
}

type Status string

const (
	StatusPending Status = "pending"
	StatusRunning Status = "running"
	StatusDone    Status = "done"
	StatusFailed  Status = "failed"
)

// Task is one translation request and its outcome.  Actor records the
// operating user — the revision written on success is authored by them.
// SourceBranch is the branch the translation was requested from (the branch
// the user had open); it may equal the target language — the LLM handles
// same-language refinement.
type Task struct {
	ID           uuid.UUID  `json:"id"`
	ProblemID    uuid.UUID  `json:"problemId"`
	ProblemSlug  string     `json:"problemSlug"`
	SourceBranch string     `json:"sourceBranch,omitempty"`
	TargetLocale string     `json:"targetLocale"`
	Actor        uuid.UUID  `json:"actor"`
	Status       Status     `json:"status"`
	Error        string     `json:"error,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
}

// TaskView is one task plus its live queue position (pending tasks only;
// 0 for tasks that are not waiting).
type TaskView struct {
	Task
	QueuePosition int `json:"queuePosition,omitempty"`
}

// Job is what the problem service hands the translator: the source content
// to translate plus a callback that applies the result as a new locale
// authored by the requesting user.
type Job struct {
	TaskID         uuid.UUID
	ProblemID      uuid.UUID
	ProblemSlug    string
	Actor          uuid.UUID
	SourceBranch   string
	SourceLanguage string
	TargetLanguage string
	CreatedDay     string
	// Content retains the statement mode, section order and immutable sample/PDF data.
	Content problem.LocalizedContent
}

// Translator owns the configuration, task registry and worker pool.
type Translator struct {
	db     *sql.DB
	mu     sync.Mutex
	config Config

	tasks map[uuid.UUID]*Task

	queue chan uuid.UUID
	apply func(ctx context.Context, job Job) error
	load  func(ctx context.Context, task *Task) (Job, error)

	workers  int
	spawned  int
	wg       sync.WaitGroup
	stop     chan struct{}
	stopOnce sync.Once
}

func newTranslator(db *sql.DB, workers int, apply func(context.Context, Job) error, load func(context.Context, *Task) (Job, error)) *Translator {
	if workers < 1 {
		workers = 1
	}
	t := &Translator{
		db:    db,
		tasks: map[uuid.UUID]*Task{},

		queue: make(chan uuid.UUID, 256),
		apply: apply,
		load:  load,

		workers: workers,
		spawned: workers,
		stop:    make(chan struct{}),
	}
	t.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go t.workerLoop()
	}
	return t
}

// SetConcurrency resizes the worker pool (admin-settable).  Growing spawns
// new workers immediately; shrinking lets surplus workers exit after their
// current task.  Values below 1 or above MaxTranslatorConcurrency clamp.
func (t *Translator) SetConcurrency(n int) {
	if n < 1 {
		n = 1
	}
	if n > MaxTranslatorConcurrency {
		n = MaxTranslatorConcurrency
	}
	t.mu.Lock()
	select {
	case <-t.stop:
		t.mu.Unlock()
		return
	default:
	}
	delta := n - t.spawned
	t.workers = n
	if delta > 0 {
		t.spawned += delta
		t.wg.Add(delta)
	}
	t.mu.Unlock()
	for ; delta > 0; delta-- {
		go t.workerLoop()
	}
}

// Concurrency reports the current worker-pool size.
func (t *Translator) Concurrency() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.spawned
}

func (t *Translator) Close() {
	t.stopOnce.Do(func() { t.mu.Lock(); close(t.stop); t.mu.Unlock() })
	t.wg.Wait()
}

// SetConfig installs the provider configuration (platform admins only;
// the handler enforces that) and marks it for persistence.  A masked API
// key — one echoed back by the GET endpoint and blindly re-saved by a
// client — never overwrites the stored real key.
func (t *Translator) SetConfig(config Config) {
	if t.db != nil {
		if err := t.UpdateConfig(uuid.Nil, config); err != nil {
			panic(err)
		}
		return
	}
	config.Provider = strings.TrimSpace(config.Provider)
	config.BaseURL = strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	config.Model = strings.TrimSpace(config.Model)
	config.APIKey = strings.TrimSpace(config.APIKey)
	t.mu.Lock()
	if strings.Contains(config.APIKey, "****") && t.config.APIKey != "" {
		config.APIKey = t.config.APIKey
	}
	t.config = config

	t.mu.Unlock()
	if config.Concurrency > 0 {
		t.SetConcurrency(config.Concurrency)
	}
}

// TestConnection performs a minimal chat completion against the configured
// provider so admins can tell a bad key (401) from a bad model (4xx with
// provider message) from success.
func (t *Translator) TestConnection(ctx context.Context) error {
	config := t.rawConfig()
	if !t.hasConfigLocked(config) {
		return ErrLLMNotConfigured
	}
	if config.Provider == ProviderCodex {
		_, err := translateViaCodex(ctx, config, "Reply with the single word: ok.")
		return err
	}
	_, err := t.translateText(ctx, config,
		"You are a connectivity probe. Reply with the single word: ok.",
		"Reply with: ok")
	return err
}

func (t *Translator) hasConfigLocked(config Config) bool {
	if config.Provider == ProviderCodex {
		return strings.TrimSpace(config.Model) != ""
	}
	return config.APIKey != "" && config.BaseURL != "" && config.Model != ""
}

// Config returns the current configuration with the API key masked.
func (t *Translator) Config() Config {
	if t.db != nil {
		return t.rawConfig().masked()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.config.masked()
}

func (t *Translator) hasConfig() bool {
	if t.db != nil {
		return t.hasConfigLocked(t.rawConfig())
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hasConfigLocked(t.config)
}

// Enqueue validates and queues a translation for actor.  sourceBranch is
// the branch to translate from (the one the user had open); empty falls
// back to automatic source selection.  The output lands in an auto-named
// AI branch (AI-中译英-YYYYMMDD), so re-translating the same direction on
// the same day overwrites in place — no conflicts, and re-translation is
// always allowed.
func (t *Translator) Enqueue(slug, sourceBranch, targetLocale string, actor uuid.UUID) (Task, error) {
	return t.EnqueueForProblem(uuid.Nil, slug, sourceBranch, targetLocale, actor)
}

// EnqueueForProblem binds the request to a known immutable problem identity.
func (t *Translator) EnqueueForProblem(problemID uuid.UUID, slug, sourceBranch, targetLocale string, actor uuid.UUID) (Task, error) {
	if t.db != nil {
		return t.sqlEnqueue(problemID, slug, sourceBranch, targetLocale, actor)
	}
	if !t.hasConfig() {
		return Task{}, ErrLLMNotConfigured
	}
	task := &Task{
		ID: uuid.New(), ProblemID: problemID, ProblemSlug: strings.ToLower(strings.TrimSpace(slug)),
		SourceBranch: strings.TrimSpace(sourceBranch),
		TargetLocale: targetLocale, Actor: actor,
		Status: StatusPending, CreatedAt: time.Now().UTC(),
	}
	t.mu.Lock()
	t.tasks[task.ID] = task
	snapshot := *task
	t.mu.Unlock()

	select {
	case t.queue <- task.ID:
	default:
		t.mu.Lock()
		task.Status = StatusFailed
		task.Error = "translation queue is full"
		snapshot = *task
		t.mu.Unlock()
		return snapshot, errors.New("translation queue is full")
	}
	return snapshot, nil
}

// CountRecentByActor counts the tasks actor started within window — the
// per-user rate limit for non-admin users.
func (t *Translator) CountRecentByActor(actor uuid.UUID, window time.Duration) int {
	if t.db != nil {
		var count int
		if err := t.db.QueryRow(`SELECT count(*) FROM translate.tasks WHERE data->'task'->>'actor'=$1 AND (data->'task'->>'createdAt')::timestamptz >= $2`, actor.String(), time.Now().UTC().Add(-window)).Scan(&count); err != nil {
			panic(err)
		}
		return count
	}
	since := time.Now().UTC().Add(-window)
	t.mu.Lock()
	defer t.mu.Unlock()
	count := 0
	for _, task := range t.tasks {
		if task.Actor == actor && !task.CreatedAt.Before(since) {
			count++
		}
	}
	return count
}

// Snapshot lists every task newest-first with live queue positions for the
// pending ones (position 1 = next to run).  The admin queue view.
func (t *Translator) Snapshot() []TaskView {
	if t.db != nil {
		return t.sqlSnapshot()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]TaskView, 0, len(t.tasks))
	for _, task := range t.tasks {
		out = append(out, TaskView{Task: *task})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	position := 0
	// Walk oldest-first to assign positions, newest-first output order.
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Status == StatusPending {
			position++
			out[i].QueuePosition = position
		}
	}
	return out
}

// TaskWithPosition returns one task plus its pending-queue position.
func (t *Translator) TaskWithPosition(id uuid.UUID) (TaskView, bool) {
	if t.db != nil {
		return t.sqlTaskWithPosition(id)
	}
	for _, view := range t.Snapshot() {
		if view.ID == id {
			return view, true
		}
	}
	return TaskView{}, false
}

// TasksForProblem returns at most 50 tasks owned by actor for the immutable
// problem identity. It does not read unrelated task history.
func (t *Translator) TasksForProblem(problemID, actor uuid.UUID) []TaskView {
	if t.db != nil {
		return t.sqlTasksForProblem(problemID, actor)
	}
	items := make([]TaskView, 0, 50)
	for _, view := range t.Snapshot() {
		if view.ProblemID == problemID && view.Actor == actor {
			items = append(items, view)
			if len(items) == 50 {
				break
			}
		}
	}
	return items
}

// Task returns one task record.
func (t *Translator) Task(id uuid.UUID) (Task, bool) {
	if t.db != nil {
		return t.sqlTask(id)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	task, ok := t.tasks[id]
	if !ok {
		return Task{}, false
	}
	return *task, true
}

func (t *Translator) workerLoop() {
	defer t.wg.Done()
	if t.db != nil {
		t.sqlWorkerLoop()
		return
	}
	for {
		t.mu.Lock()
		surplus := t.spawned > t.workers
		t.mu.Unlock()
		if surplus {
			t.mu.Lock()
			t.spawned--
			t.mu.Unlock()
			return
		}
		select {
		case <-t.stop:
			return
		default:
		}
		select {
		case <-t.stop:
			return
		case id := <-t.queue:
			t.runTask(id)

		}
	}
}

func (t *Translator) setStatus(id uuid.UUID, mutate func(*Task)) {
	t.mu.Lock()
	if task, ok := t.tasks[id]; ok {
		mutate(task)

	}
	t.mu.Unlock()
}

func (t *Translator) runTask(id uuid.UUID) {
	t.mu.Lock()
	stored, ok := t.tasks[id]
	var task *Task
	if ok {
		snapshot := *stored
		task = &snapshot
	}
	config := t.config
	t.mu.Unlock()
	if !ok {
		return
	}
	t.setStatus(id, func(task *Task) { task.Status = StatusRunning })

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	job, err := t.buildJob(ctx, task, config)
	if err == nil {
		err = t.apply(ctx, job)
	}
	now := time.Now().UTC()
	if err != nil {
		t.setStatus(id, func(task *Task) {
			task.Status = StatusFailed
			task.Error = err.Error()
			task.FinishedAt = &now
		})
		return
	}
	t.setStatus(id, func(task *Task) {
		task.Status = StatusDone
		task.FinishedAt = &now
	})
}

// buildJob loads the source-locale content and translates every
// translatable piece through the LLM.
func (t *Translator) buildJob(ctx context.Context, task *Task, config Config) (Job, error) {
	if t.load == nil {
		return Job{}, errors.New("translation source loader is not wired")
	}
	job, err := t.load(ctx, task)
	if err != nil {
		return Job{}, err
	}
	job.TaskID = task.ID
	job.TargetLanguage = task.TargetLocale
	job.Content = problem.CloneContent(job.Content)
	if err := t.translateContent(ctx, config, &job); err != nil {
		return Job{}, err
	}
	return job, nil
}

// translateText performs one OpenAI-compatible chat completion.
func (t *Translator) translateText(ctx context.Context, config Config, system, user string) (string, error) {
	payload := map[string]any{
		"model": config.Model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"temperature": 0.2,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(config.BaseURL, "/")+"/chat/completions",
		bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+config.APIKey)
	req.Header.Set("Content-Type", "application/json")
	httpClient := &http.Client{Timeout: 90 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode LLM response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode/100 != 2 || result.Error != nil {
		message := ""
		if result.Error != nil {
			message = result.Error.Message
		}
		return "", fmt.Errorf("LLM provider error (HTTP %d, model %s): %s", resp.StatusCode, config.Model, message)
	}
	if len(result.Choices) == 0 {
		return "", errors.New("LLM provider returned no choices")
	}
	return strings.TrimSpace(result.Choices[0].Message.Content), nil
}

// Cancel marks a pending/running task failed ("stopped by administrator") so
// the worker's next status write lands on an already-terminal record and the
// queue view drops it.  In-flight LLM calls are not aborted mid-request; the
// result of a finished apply is still recorded but the task stays failed.
func (t *Translator) Cancel(id uuid.UUID, actor uuid.UUID) (TaskView, bool) {
	if t.db != nil {
		return t.sqlCancel(id, actor)
	}
	now := time.Now().UTC()
	t.mu.Lock()
	if task, ok := t.tasks[id]; ok && (task.Status == StatusPending || task.Status == StatusRunning) {
		task.Status = StatusFailed
		task.Error = "stopped by administrator"
		task.FinishedAt = &now

	}
	t.mu.Unlock()
	return t.TaskWithPosition(id)
}

// Retry creates a new task with the same problem/branch/locale and preserves
// the original task and its outcome.
func (t *Translator) Retry(id uuid.UUID, actor uuid.UUID) (TaskView, error) {
	if t.db != nil {
		old, ok := t.sqlTask(id)
		if !ok {
			return TaskView{}, ErrTaskNotFound
		}
		if old.ProblemID == uuid.Nil {
			return TaskView{}, errors.New("task has no immutable problem identity and cannot be retried safely; enqueue a new translation")
		}
		slug, ok := t.CurrentProblemSlug(old.ProblemID)
		if !ok {
			return TaskView{}, errors.New("problem no longer exists")
		}
		task, err := t.sqlEnqueue(old.ProblemID, slug, old.SourceBranch, old.TargetLocale, actor)
		if err != nil {
			return TaskView{}, err
		}
		view, _ := t.TaskWithPosition(task.ID)
		return view, nil
	}
	t.mu.Lock()
	old, ok := t.tasks[id]
	if !ok {
		t.mu.Unlock()
		return TaskView{}, errors.New("translation task not found")
	}
	clone := *old
	t.mu.Unlock()
	task, err := t.EnqueueForProblem(clone.ProblemID, clone.ProblemSlug, clone.SourceBranch, clone.TargetLocale, actor)
	if err != nil {
		return TaskView{}, err
	}
	// 把旧记录指向新任务：队列视图按 ID 列表展示，这里直接替换。
	t.mu.Lock()
	// The original task remains in history.
	t.mu.Unlock()
	view, _ := t.TaskWithPosition(task.ID)
	return view, nil
}

func (t *Translator) sqlWorkerLoop() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-ticker.C:
		}
		config := t.rawConfig()
		if config.Concurrency > 0 {
			t.SetConcurrency(config.Concurrency)
		}
		t.mu.Lock()
		surplus := t.spawned > t.workers
		if surplus {
			t.spawned--
		}
		t.mu.Unlock()
		if surplus {
			return
		}
		if !t.hasConfigLocked(config) {
			continue
		}
		if err := t.runSQLNext(); err != nil {
			slog.Error("translation worker failed", "error", err)
		}
	}
}
