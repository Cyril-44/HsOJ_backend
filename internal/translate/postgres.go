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
func (t *Translator) sqlEnqueue(slug, branch, locale string, actor uuid.UUID) (Task, error) {
	if !t.hasConfigLocked(t.rawConfig()) {
		return Task{}, ErrLLMNotConfigured
	}
	task := Task{ID: uuid.New(), ProblemSlug: strings.ToLower(strings.TrimSpace(slug)), SourceBranch: strings.TrimSpace(branch), TargetLocale: locale, Actor: actor, Status: StatusPending, CreatedAt: time.Now().UTC()}
	u, err := store.BeginUnit(t.db, context.Background(), true, actor, "translation_enqueue", "translate problem")
	if err != nil {
		return Task{}, err
	}
	defer u.Tx.Rollback()
	if err := u.Save([]store.Row{store.NewRow("translate.tasks", "", task.ID.String(), taskRow{Task: task})}); err != nil {
		return Task{}, err
	}
	return task, nil
}
func (t *Translator) sqlSnapshot() []TaskView {
	rows, err := t.db.Query(`SELECT data FROM translate.tasks WHERE deleted_at IS NULL ORDER BY (data->'task'->>'createdAt') DESC,id DESC`)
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
	err = u.Tx.QueryRow(`SELECT id FROM translate.tasks WHERE deleted_at IS NULL AND (data->'task'->>'status'='pending' OR (data->'task'->>'status'='running' AND (data->>'leaseUntil')::timestamptz<now())) ORDER BY data->'task'->>'createdAt',id LIMIT 1`).Scan(&id)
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
