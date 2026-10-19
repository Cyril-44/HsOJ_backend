package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

type submissionRow struct {
	Submission    Submission `json:"submission"`
	Source        string     `json:"source"`
	PartnerSource string     `json:"partnerSource"`
}
type revisionRow struct {
	Revision        SubmissionRevision `json:"revision"`
	ExpectedCaseIDs []string           `json:"expectedCaseIds"`
	ScoreMeta       *scoreSnapshot     `json:"scoreMeta"`
}
type requestRow struct {
	Key    string
	Record idempotencyRecord
}
type queuedJob struct {
	Job         Job        `json:"job"`
	PublishedAt *time.Time `json:"publishedAt,omitempty"`
	Sample      bool       `json:"sample,omitempty"`
}

func (s *Service) UseDatabase(db *sql.DB) error {
	var ready bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM judge.submissions)`).Scan(&ready); err != nil {
		return err
	}
	s.db = db
	s.items = nil
	s.byJob = nil
	s.artifacts = nil
	s.idempotency = nil
	s.sampleResults = nil
	return nil
}

func (s *Service) runDatabase(scope string, actor uuid.UUID, write bool, action, reason string, run func(*Service) error) error {
	u, err := store.BeginUnit(s.db, context.Background(), write, actor, action, reason)
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	next := NewService(s.problems, s.identities)
	next.objects = s.objects
	next.storageInfo = s.storageInfo
	next.contestVisibility = s.contestVisibility
	next.teamAccess = s.teamAccess
	load := func(table, scope string, decode func(store.Row) error) error {
		rows, err := u.Load(table, scope)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := decode(row); err != nil {
				return err
			}
		}
		return nil
	}
	// Results arrive with a job UUID; the relation resolves the submission.
	if scope != "" {
		var parent string
		err := u.Tx.QueryRow(`SELECT parent_id FROM judge.jobs WHERE id=$1 AND deleted_at IS NULL`, scope).Scan(&parent)
		if err == nil {
			scope = parent
		} else if err != sql.ErrNoRows {
			return err
		}
	}
	if err := load("judge.submissions", scope, func(row store.Row) error {
		value, err := store.DecodeRow[submissionRow](row)
		if err != nil {
			return err
		}
		next.items[value.Submission.ID] = &StoredSubmission{Submission: value.Submission, source: value.Source, partnerSource: value.PartnerSource, jobs: map[uuid.UUID]uuid.UUID{}}
		return nil
	}); err != nil {
		return err
	}
	for _, table := range []string{"judge.revisions", "judge.jobs", "judge.artifacts"} {
		if err := load(table, scope, func(row store.Row) error {
			parent, err := uuid.Parse(row.Parent)
			if err != nil {
				return err
			}
			submission := next.items[parent]
			if submission == nil {
				u.Ignore(row)
				return nil
			}
			switch table {
			case "judge.revisions":
				value, err := store.DecodeRow[revisionRow](row)
				if err != nil {
					return err
				}
				value.Revision.ExpectedCaseIDs = value.ExpectedCaseIDs
				value.Revision.scoreMeta = value.ScoreMeta
				submission.revisions = append(submission.revisions, value.Revision)
			case "judge.jobs":
				jobID, err := uuid.Parse(row.ID)
				if err != nil {
					return err
				}
				next.byJob[jobID] = parent
				submission.jobs[jobID] = parent
			case "judge.artifacts":
				value, err := store.DecodeRow[storedArtifact](row)
				if err != nil {
					return err
				}
				id, err := uuid.Parse(row.ID)
				if err != nil {
					return err
				}
				next.artifacts[id] = value
			}
			return nil
		}); err != nil {
			return err
		}
	}
	// Idempotency survives process restarts and is serialized with creation.
	if action == "Create" {
		if err := load("judge.idempotency", "", func(row store.Row) error {
			value, err := store.DecodeRow[requestRow](row)
			if err != nil {
				return err
			}
			next.idempotency[value.Key] = value.Record
			return nil
		}); err != nil {
			return err
		}
	}
	for _, submission := range next.items {
		sort.Slice(submission.revisions, func(i, j int) bool { return submission.revisions[i].RevisionNo < submission.revisions[j].RevisionNo })
	}
	if err := run(next); err != nil {
		return err
	}
	if !write {
		return nil
	}
	return u.Save(next.databaseRows())
}

func (s *Service) databaseRows() []store.Row {
	rows := []store.Row{}
	add := func(table, parent, id string, value any) { rows = append(rows, store.NewRow(table, parent, id, value)) }
	for id, value := range s.items {
		add("judge.submissions", "", id.String(), submissionRow{value.Submission, value.source, value.partnerSource})
		for _, revision := range value.revisions {
			add("judge.revisions", id.String(), revision.ID.String(), revisionRow{revision, revision.ExpectedCaseIDs, revision.scoreMeta})
		}
		for jobID := range value.jobs {
			add("judge.jobs", id.String(), jobID.String(), id.String())
		}
	}
	for id, value := range s.artifacts {
		add("judge.artifacts", value.SubmissionID.String(), id.String(), value)
	}
	for key, value := range s.idempotency {
		add("judge.idempotency", "", key, requestRow{key, value})
	}
	for _, job := range s.pendingJobs {
		add("judge.outbox", "", job.Job.JobID, job)
	}
	return rows
}

// captureJob stages queue work in the same transaction as the submission.
func (s *Service) captureJob(_ context.Context, job Job) error {
	s.pendingJobs = append(s.pendingJobs, queuedJob{Job: job})
	return nil
}

func (s *Service) captureSampleJob(_ context.Context, job Job) error {
	s.pendingJobs = append(s.pendingJobs, queuedJob{Job: job, Sample: true})
	return nil
}

// DispatchJobs sends committed work. A crash after publish can replay the same
// job UUID; result application is idempotent. The database retains every job.
func (s *Service) DispatchJobs(ctx context.Context, publish JobPublisher) error {
	if s.db == nil || publish == nil {
		return nil
	}
	for {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		var id string
		var raw []byte
		err = tx.QueryRowContext(ctx, `SELECT id,data FROM judge.outbox WHERE deleted_at IS NULL AND data->>'publishedAt' IS NULL ORDER BY updated_at,id FOR UPDATE SKIP LOCKED LIMIT 1`).Scan(&id, &raw)
		if err == sql.ErrNoRows {
			tx.Rollback()
			return nil
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		var entry queuedJob
		if err = json.Unmarshal(raw, &entry); err != nil {
			tx.Rollback()
			return err
		}
		if err = publish(ctx, entry.Job); err != nil {
			tx.Rollback()
			return err
		}
		now := time.Now().UTC()
		entry.PublishedAt = &now
		raw, err = json.Marshal(entry)
		if err != nil {
			tx.Rollback()
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE judge.outbox SET data=$2,updated_at=now() WHERE id=$1`, id, raw); err != nil {
			tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
	}
}

func (s *Service) storeSQLSampleResult(result JobResult) error {
	u, err := store.BeginUnit(s.db, context.Background(), true, uuid.Nil, "sample_result", "")
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	// Only sample jobs actually registered by this backend accept sample results.
	var raw []byte
	if err := u.Tx.QueryRow(`SELECT data FROM judge.outbox WHERE id=$1 AND deleted_at IS NULL`, result.JobID).Scan(&raw); err == sql.ErrNoRows {
		return nil
	} else if err != nil {
		return err
	}
	var queued queuedJob
	if err := json.Unmarshal(raw, &queued); err != nil {
		return err
	}
	if !queued.Sample {
		return nil
	}
	if queued.Job.RunID != result.RunID || !validJobResult(result, testCaseIDs(queued.Job.Tests)) {
		return ErrInvalidSubmission
	}
	existing, err := u.Load("judge.sample_results", result.JobID)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return nil
	}
	return u.Save([]store.Row{store.NewRow("judge.sample_results", "", result.JobID, result)})
}
