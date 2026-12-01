package translate

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

type taskRow struct {
	Task       Task       `json:"task"`
	LeaseUntil *time.Time `json:"leaseUntil,omitempty"`
	LeaseToken uuid.UUID  `json:"leaseToken"`
}

func NewDatabase(db *sql.DB, workers int, apply func(context.Context, Job) error, load func(context.Context, *Task) (Job, error)) *Translator {
	return newTranslator(db, workers, apply, load)
}
func (t *Translator) rawConfig() Config {
	if t.db == nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		return t.config
	}
	var raw []byte
	err := t.db.QueryRow(`SELECT data FROM translate.config WHERE id='active' AND deleted_at IS NULL`).Scan(&raw)
	if err == sql.ErrNoRows {
		return Config{}
	}
	if err != nil {
		panic(err)
	}
	var config Config
	if err := json.Unmarshal(raw, &config); err != nil {
		panic(err)
	}
	return config
}
func (t *Translator) UpdateConfig(actor uuid.UUID, config Config) error {
	if t.db == nil {
		t.SetConfig(config)
		return nil
	}
	u, err := store.BeginUnit(t.db, context.Background(), true, actor, "translation_config", "provider settings")
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	rows, err := u.Load("translate.config", "active")
	if err != nil {
		return err
	}
	config.Provider = strings.TrimSpace(config.Provider)
	config.BaseURL = strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	config.Model = strings.TrimSpace(config.Model)
	config.APIKey = strings.TrimSpace(config.APIKey)
	if strings.Contains(config.APIKey, "****") && len(rows) > 0 {
		old, err := store.DecodeRow[Config](rows[0])
		if err != nil {
			return err
		}
		config.APIKey = old.APIKey
	}
	if config.Concurrency < 1 {
		config.Concurrency = 3
	}
	if config.Concurrency > MaxTranslatorConcurrency {
		config.Concurrency = MaxTranslatorConcurrency
	}
	if err := u.Save([]store.Row{store.NewRow("translate.config", "", "active", config)}); err != nil {
		return err
	}
	t.SetConcurrency(config.Concurrency)
	return nil
}
func (t *Translator) sqlEnqueue(problemID uuid.UUID, slug, branch, locale string, actor uuid.UUID) (Task, error) {
	if !t.hasConfigLocked(t.rawConfig()) {
		return Task{}, ErrLLMNotConfigured
	}
	slug = strings.ToLower(strings.TrimSpace(slug))
	task := Task{ID: uuid.New(), ProblemID: problemID, ProblemSlug: slug, SourceBranch: strings.TrimSpace(branch), TargetLocale: locale, Actor: actor, Status: StatusPending, CreatedAt: time.Now().UTC()}
	u, err := store.BeginUnit(t.db, context.Background(), true, actor, "translation_enqueue", "translate problem")
	if err != nil {
		return Task{}, err
	}
	defer u.Tx.Rollback()
	var verifiedID uuid.UUID
	if err := u.Tx.QueryRow(`SELECT id FROM problem.problems WHERE id=$1 AND slug=$2 AND deleted_at IS NULL FOR SHARE`, problemID, slug).Scan(&verifiedID); err != nil {
		return Task{}, err
	}
	if err := u.Save([]store.Row{store.NewRow("translate.tasks", "", task.ID.String(), taskRow{Task: task})}); err != nil {
		return Task{}, err
	}
	return task, nil
}
func (t *Translator) sqlSnapshot() []TaskView {
	rows, err := t.db.Query(`SELECT data FROM translate.tasks WHERE deleted_at IS NULL ORDER BY (data->'task'->>'createdAt')::timestamptz DESC,id DESC`)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	out := []TaskView{}
	for rows.Next() {
		var raw []byte
		var value taskRow
		if err := rows.Scan(&raw); err != nil {
			panic(err)
		}
		if err := json.Unmarshal(raw, &value); err != nil {
			panic(err)
		}
		out = append(out, TaskView{Task: value.Task})
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	position := 0
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Status == StatusPending {
			position++
			out[i].QueuePosition = position
		}
	}
	return out
}

func (t *Translator) sqlTasksForProblem(problemID, actor uuid.UUID) []TaskView {
	rows, err := t.db.Query(`
SELECT task.data,
 CASE WHEN task.data->'task'->>'status'='pending' THEN (
   SELECT count(*) FROM translate.tasks queued
   WHERE queued.deleted_at IS NULL AND queued.data->'task'->>'status'='pending'
     AND ((queued.data->'task'->>'createdAt')::timestamptz < (task.data->'task'->>'createdAt')::timestamptz
       OR ((queued.data->'task'->>'createdAt')::timestamptz = (task.data->'task'->>'createdAt')::timestamptz AND queued.id<=task.id))
 ) ELSE 0 END
FROM translate.tasks task
WHERE task.deleted_at IS NULL AND task.data->'task'->>'problemId'=$1 AND task.data->'task'->>'actor'=$2
ORDER BY (task.data->'task'->>'createdAt')::timestamptz DESC,task.id DESC
LIMIT 50`, problemID.String(), actor.String())
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	out := make([]TaskView, 0, 50)
	for rows.Next() {
		var raw []byte
		var position int
		var value taskRow
		if err := rows.Scan(&raw, &position); err != nil {
			panic(err)
		}
		if err := json.Unmarshal(raw, &value); err != nil {
			panic(err)
		}
		out = append(out, TaskView{Task: value.Task, QueuePosition: position})
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out
}

func (t *Translator) sqlTaskWithPosition(id uuid.UUID) (TaskView, bool) {
	var raw []byte
	var position int
	err := t.db.QueryRow(`
SELECT task.data,
 CASE WHEN task.data->'task'->>'status'='pending' THEN (
   SELECT count(*) FROM translate.tasks queued
   WHERE queued.deleted_at IS NULL AND queued.data->'task'->>'status'='pending'
     AND ((queued.data->'task'->>'createdAt')::timestamptz < (task.data->'task'->>'createdAt')::timestamptz
       OR ((queued.data->'task'->>'createdAt')::timestamptz = (task.data->'task'->>'createdAt')::timestamptz AND queued.id<=task.id))
 ) ELSE 0 END
FROM translate.tasks task WHERE task.id=$1 AND task.deleted_at IS NULL`, id.String()).Scan(&raw, &position)
	if err == sql.ErrNoRows {
		return TaskView{}, false
	}
	if err != nil {
		panic(err)
	}
	var value taskRow
	if err := json.Unmarshal(raw, &value); err != nil {
		panic(err)
	}
	return TaskView{Task: value.Task, QueuePosition: position}, true
}

// CurrentProblemSlug resolves an immutable problem identity without scanning
// translation history. Retry reuses this current slug before row-lock validation.
func (t *Translator) CurrentProblemSlug(problemID uuid.UUID) (string, bool) {
	if t.db == nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		for _, task := range t.tasks {
			if task.ProblemID == problemID {
				return task.ProblemSlug, true
			}
		}
		return "", false
	}
	var slug string
	err := t.db.QueryRow(`SELECT slug FROM problem.problems WHERE id=$1 AND deleted_at IS NULL`, problemID).Scan(&slug)
	if err == sql.ErrNoRows {
		return "", false
	}
	if err != nil {
		panic(err)
	}
	return slug, true
}
func (t *Translator) sqlTask(id uuid.UUID) (Task, bool) {
	var raw []byte
	err := t.db.QueryRow(`SELECT data FROM translate.tasks WHERE id=$1 AND deleted_at IS NULL`, id.String()).Scan(&raw)
	if err == sql.ErrNoRows {
		return Task{}, false
	}
	if err != nil {
		panic(err)
	}
	var value taskRow
	if err := json.Unmarshal(raw, &value); err != nil {
		panic(err)
	}
	return value.Task, true
}
func (t *Translator) sqlCancel(id, actor uuid.UUID) (TaskView, bool) {
	u, err := store.BeginUnit(t.db, context.Background(), true, actor, "translation_cancel", "stopped by administrator")
	if err != nil {
		panic(err)
	}
	defer u.Tx.Rollback()
	rows, err := u.Load("translate.tasks", id.String())
	if err != nil {
		panic(err)
	}
	if len(rows) == 0 {
		return TaskView{}, false
	}
	value, err := store.DecodeRow[taskRow](rows[0])
	if err != nil {
		panic(err)
	}
	if value.Task.Status == StatusPending || value.Task.Status == StatusRunning {
		now := time.Now().UTC()
		value.Task.Status = StatusFailed
		value.Task.Error = "stopped by administrator"
		value.Task.FinishedAt = &now
		value.LeaseUntil = nil
		if err := u.Save([]store.Row{store.NewRow("translate.tasks", "", id.String(), value)}); err != nil {
			panic(err)
		}
	}
	return t.TaskWithPosition(id)
}

// A worker claims a database row with a bounded lease. Expired work can be
// recovered by another instance without loading a startup task registry.
func (t *Translator) runSQLNext() error {
	u, err := store.BeginUnit(t.db, context.Background(), true, uuid.Nil, "translation_claim", "worker lease")
	if err != nil {
		return err
	}
	var id string
	err = u.Tx.QueryRow(`SELECT id FROM translate.tasks WHERE deleted_at IS NULL AND (data->'task'->>'status'='pending' OR (data->'task'->>'status'='running' AND (data->>'leaseUntil')::timestamptz<now())) ORDER BY (data->'task'->>'createdAt')::timestamptz,id LIMIT 1`).Scan(&id)
	if err != nil {
		u.Tx.Rollback()
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	rows, err := u.Load("translate.tasks", id)
	if err != nil {
		u.Tx.Rollback()
		return err
	}
	value, err := store.DecodeRow[taskRow](rows[0])
	if err != nil {
		u.Tx.Rollback()
		return err
	}
	until := time.Now().UTC().Add(3 * time.Minute)
	value.LeaseUntil = &until
	value.LeaseToken = uuid.New()
	value.Task.Status = StatusRunning
	if value.Task.ProblemID == uuid.Nil {
		value.Task.Status = StatusFailed
		value.Task.Error = "task has no immutable problem identity and cannot be run safely; enqueue a new translation"
		now := time.Now().UTC()
		value.Task.FinishedAt = &now
		value.LeaseUntil = nil
		if err := u.Save([]store.Row{store.NewRow("translate.tasks", "", id, value)}); err != nil {
			u.Tx.Rollback()
			return err
		}
		return nil
	}
	if err := u.Save([]store.Row{store.NewRow("translate.tasks", "", id, value)}); err != nil {
		u.Tx.Rollback()
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	job, workErr := t.buildJob(ctx, &value.Task, t.rawConfig())
	// Cancellation takes effect before a new problem revision is written.
	current, ok := t.sqlTask(value.Task.ID)
	if !ok || current.Status != StatusRunning {
		return nil
	}
	if workErr == nil {
		workErr = t.apply(ctx, job)
	}
	complete, err := store.BeginUnit(t.db, context.Background(), true, value.Task.Actor, "translation_finish", "worker result")
	if err != nil {
		return err
	}
	defer complete.Tx.Rollback()
	rows, err = complete.Load("translate.tasks", id)
	if err != nil {
		return err
	}
	latest, err := store.DecodeRow[taskRow](rows[0])
	if err != nil {
		return err
	}
	if latest.Task.Status != StatusRunning || latest.LeaseToken != value.LeaseToken {
		return nil
	}
	now := time.Now().UTC()
	latest.Task.FinishedAt = &now
	latest.Task.Status = StatusDone
	latest.LeaseUntil = nil
	if workErr != nil {
		latest.Task.Status = StatusFailed
		latest.Task.Error = workErr.Error()
	}
	return complete.Save([]store.Row{store.NewRow("translate.tasks", "", id, latest)})
}
