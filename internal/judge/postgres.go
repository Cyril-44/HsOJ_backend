package judge

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/store"
)

type submissionRow struct {
	SharingHistory     []SubmissionSharing `json:"sharingHistory"`
	Temporary          *TemporarySnapshot  `json:"temporary,omitempty"`
	Answers            []SubmittedAnswer   `json:"answers,omitempty"`
	Submission         Submission          `json:"submission"`
	Source             string              `json:"source"`
	SourceBytes        string              `json:"sourceBytes,omitempty"`
	PartnerSource      string              `json:"partnerSource"`
	PartnerSourceBytes string              `json:"partnerSourceBytes,omitempty"`
}
type revisionRow struct {
	Revision        SubmissionRevision `json:"revision"`
	ExpectedCaseIDs []string           `json:"expectedCaseIds"`
	ScoreMeta       *scoreSnapshot     `json:"scoreMeta"`
	PartialCases    map[string]bool    `json:"partialCases,omitempty"`
}
type requestRow struct {
	Key    string
	Record idempotencyRecord
}
type queuedJob struct {
	Job          Job        `json:"job"`
	Priority     *int       `json:"priority,omitempty"`
	PublishedAt  *time.Time `json:"publishedAt,omitempty"`
	TerminatedAt *time.Time `json:"terminatedAt,omitempty"`
	Sample       bool       `json:"sample,omitempty"`
	SampleOwner  uuid.UUID  `json:"sampleOwner,omitempty"`
	SampleSlug   string     `json:"sampleSlug,omitempty"`
	BatchID      string     `json:"batchId,omitempty"`
}

func (s *Service) UseDatabase(db *sql.DB) error {
	var ready bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM judge.submissions)`).Scan(&ready); err != nil {
		return err
	}
	s.db = db
	s.batchCommitSlots = make(chan struct{}, 2)
	s.items = nil
	s.byJob = nil
	s.artifacts = nil
	s.idempotency = nil
	s.sampleResults = nil
	return nil
}

func (s *Service) runDatabase(scope string, actor uuid.UUID, write bool, action, reason string, run func(*Service) error) error {
	return s.runDatabaseContext(context.Background(), scope, actor, write, action, reason, run)
}

func (s *Service) runDatabaseContext(ctx context.Context, scope string, actor uuid.UUID, write bool, action, reason string, run func(*Service) error) error {
	u, err := store.BeginUnit(s.db, ctx, write, actor, action, reason)
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	next := NewService(s.problems, s.identities)
	next.tx = u.Tx
	next.objects = s.objects
	next.artifactStore = s.artifactStore
	next.storageInfo = s.storageInfo
	next.contestVisibility = s.contestVisibility
	next.teamAccess = s.teamAccess
	load := func(table, scope string, decode func(store.Row) error) error {
		if table == "judge.submissions" && scope != "" {
			row, err := u.LoadOne(table, "", scope)
			if err == sql.ErrNoRows {
				return nil
			}
			if err != nil {
				return err
			}
			return decode(row)
		}
		var rows []store.Row
		var err error
		if scope == "" {
			rows, err = u.Load(table, scope)
		} else {
			rows, err = u.LoadChildren(table, scope)
		}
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
	slugs := map[uuid.UUID]string{}
	problemRows, err := u.Tx.Query(`SELECT DISTINCT p.id,p.slug FROM problem.problems p JOIN judge.submissions s ON (s.data->'submission'->>'problemId')::uuid=p.id WHERE s.deleted_at IS NULL AND s.parent_id='' AND ($1='' OR s.id=$1)`, scope)
	if err != nil {
		return err
	}
	for problemRows.Next() {
		var id uuid.UUID
		var slug string
		if err := problemRows.Scan(&id, &slug); err != nil {
			problemRows.Close()
			return err
		}
		slugs[id] = slug
	}
	err = problemRows.Err()
	problemRows.Close()
	if err != nil {
		return err
	}
	if err := load("judge.submissions", scope, func(row store.Row) error {
		value, err := store.DecodeRow[submissionRow](row)
		if err != nil {
			return err
		}
		if slug, ok := slugs[value.Submission.ProblemID]; ok {
			value.Submission.ProblemSlug = slug
		}
		if value.Submission.CodeBytes == 0 {
			value.Submission.CodeBytes = submissionCodeBytes(value.Source, value.PartnerSource, value.Answers)
		}
		source, err := restorePersistedSource(value.Source, value.SourceBytes)
		if err != nil {
			return err
		}
		partnerSource, err := restorePersistedSource(value.PartnerSource, value.PartnerSourceBytes)
		if err != nil {
			return err
		}
		next.items[value.Submission.ID] = &StoredSubmission{sharingHistory: value.SharingHistory, Submission: value.Submission, temporary: value.Temporary, source: source, partnerSource: partnerSource, answers: value.Answers, jobs: map[uuid.UUID]uuid.UUID{}}
		return nil
	}); err != nil {
		return err
	}
	missingBatchSubIDs := make([]uuid.UUID, 0)
	batchIDSet := make(map[uuid.UUID]struct{})
	batchIDs := make([]uuid.UUID, 0)
	for id, sub := range next.items {
		if sub.BatchID != uuid.Nil {
			if _, ok := batchIDSet[sub.BatchID]; !ok {
				batchIDSet[sub.BatchID] = struct{}{}
				batchIDs = append(batchIDs, sub.BatchID)
			}
			if sub.BatchContestant == "" {
				missingBatchSubIDs = append(missingBatchSubIDs, id)
			}
		}
	}
	if len(batchIDs) > 0 {
		metaRows, err := u.Tx.Query(`SELECT id,contest_id::uuid,owner_id FROM judge.contest_batches WHERE id=ANY($1::uuid[])`, batchIDs)
		if err != nil {
			return err
		}
		batchMeta := make(map[uuid.UUID][2]uuid.UUID, len(batchIDs))
		for metaRows.Next() {
			var bID, cID, oID uuid.UUID
			if err := metaRows.Scan(&bID, &cID, &oID); err != nil {
				metaRows.Close()
				return err
			}
			batchMeta[bID] = [2]uuid.UUID{cID, oID}
		}
		err = metaRows.Err()
		metaRows.Close()
		if err != nil {
			return err
		}
		for _, sub := range next.items {
			if sub.BatchID != uuid.Nil {
				if meta, ok := batchMeta[sub.BatchID]; ok {
					sub.batchContestID = meta[0]
					sub.batchOwnerID = meta[1]
				}
			}
		}
	}
	if len(missingBatchSubIDs) > 0 {
		batchRows, err := u.Tx.Query(`SELECT submission_id,contestant FROM judge.contest_batch_entries WHERE submission_id=ANY($1::uuid[])`, missingBatchSubIDs)
		if err != nil {
			return err
		}
		for batchRows.Next() {
			var subID uuid.UUID
			var contestant string
			if err := batchRows.Scan(&subID, &contestant); err != nil {
				batchRows.Close()
				return err
			}
			if sub := next.items[subID]; sub != nil {
				sub.BatchContestant = strings.TrimSpace(contestant)
			}
		}
		err = batchRows.Err()
		batchRows.Close()
		if err != nil {
			return err
		}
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
				value.Revision.partialCases = value.PartialCases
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
		source, sourceBytes := persistSource(value.source)
		partnerSource, partnerSourceBytes := persistSource(value.partnerSource)
		add("judge.submissions", "", id.String(), submissionRow{SharingHistory: value.sharingHistory, Temporary: value.temporary, Submission: value.Submission, Source: source, SourceBytes: sourceBytes, PartnerSource: partnerSource, PartnerSourceBytes: partnerSourceBytes, Answers: value.answers})
		for _, revision := range value.revisions {
			add("judge.revisions", id.String(), revision.ID.String(), revisionRow{
				Revision: revision, ExpectedCaseIDs: revision.ExpectedCaseIDs,
				ScoreMeta: revision.scoreMeta, PartialCases: revision.partialCases,
			})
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

// persistSource keeps PostgreSQL text JSON valid while retaining arbitrary source bytes.
func persistSource(source string) (display, encoded string) {
	if utf8.ValidString(source) && !strings.ContainsRune(source, '\x00') {
		return source, ""
	}
	encoded = base64.StdEncoding.EncodeToString([]byte(source))
	display = strings.ToValidUTF8(source, "�")
	display = strings.ReplaceAll(display, "\x00", "�")
	return display, encoded
}

func restorePersistedSource(display, encoded string) (string, error) {
	if encoded == "" {
		return display, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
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

// DispatchJobs publishes already committed batches without waiting for
// judgement. Every batch contains all subtasks/cases of its submissions.
// Partial publication can replay on retry; worker results remain idempotent.
func (s *Service) DispatchJobs(ctx context.Context, publish func(context.Context, []Job) error) error {
	return s.dispatchJobs(ctx, publish, nil)
}

// DispatchReadyJobs leaves the bulk backlog in PostgreSQL once Redis has
// enough work for the workers. Interactive jobs and raised priorities can pass.
func (s *Service) DispatchReadyJobs(ctx context.Context, client *redis.Client, stream string) error {
	if client == nil {
		return ErrJudgeUnavailable
	}
	return s.dispatchJobs(ctx, func(ctx context.Context, jobs []Job) error { return PublishJobs(ctx, client, stream, jobs) }, func(ctx context.Context) (bool, error) {
		items, err := client.ZRange(ctx, stream+":ready", 255, 255).Result()
		return len(items) > 0, err
	})
}
func (s *Service) dispatchJobs(ctx context.Context, publish func(context.Context, []Job) error, readyFull func(context.Context) (bool, error)) error {
	if s.db == nil || publish == nil {
		return nil
	}
	for {
		var full bool
		var err error
		if readyFull != nil {
			if full, err = readyFull(ctx); err != nil {
				return err
			}
		}
		count, err := s.dispatchJobBatch(ctx, publish, full)
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
	}
}

func (s *Service) dispatchJobBatch(ctx context.Context, publish func(context.Context, []Job) error, readyFull bool) (int, error) {
	u, err := store.BeginUnit(s.db, ctx, true, uuid.Nil, "dispatch_judge_jobs", "")
	if err != nil {
		return 0, err
	}
	defer u.Tx.Rollback()
	filter := ""
	if readyFull {
		filter = ` AND (queue_priority > -10 OR data->>'batchId' IS NULL)`
	}
	rows, err := u.Tx.QueryContext(ctx, `SELECT id,data FROM judge.outbox WHERE deleted_at IS NULL AND data->>'publishedAt' IS NULL AND data->>'terminatedAt' IS NULL`+filter+` ORDER BY queue_priority DESC,updated_at,COALESCE(data->'job'->>'problem_id',''),id FOR UPDATE SKIP LOCKED LIMIT 64`)
	if err != nil {
		return 0, err
	}
	var ids []string
	var jobs []Job
	for rows.Next() {
		var id string
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		var entry queuedJob
		if err = json.Unmarshal(raw, &entry); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
		entry.Job.Priority = effectivePriority(entry)
		jobs = append(jobs, entry.Job)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	if len(jobs) == 0 {
		return 0, nil
	}
	if err = publish(ctx, jobs); err != nil {
		return 0, err
	}
	_, err = u.Tx.ExecContext(ctx, `UPDATE judge.outbox SET data=jsonb_set(data,'{publishedAt}',to_jsonb($2::text)),updated_at=now()
		WHERE parent_id='' AND id=ANY($1::text[])`, ids, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	if err = u.Tx.Commit(); err != nil {
		return 0, err
	}
	return len(jobs), nil
}

func effectivePriority(entry queuedJob) int {
	if entry.Priority != nil {
		return *entry.Priority
	}
	if entry.BatchID != "" && !entry.Sample {
		return -10
	}
	return 0
}

func (s *Service) storeSQLSampleResult(ctx context.Context, result JobResult, records []StoredObject) error {
	u, err := store.BeginUnit(s.db, ctx, true, uuid.Nil, "sample_result", "")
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
	// Batch results are accepted only through the canonical submission result
	// path. A sample outbox row carrying a batch identity is a retired format.
	if queued.BatchID != "" {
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
	if len(records) > 0 {
		if s.artifactStore == nil {
			return ErrJudgeUnavailable
		}
		if err := s.artifactStore.RegisterJudgeArtifacts(ctx, u.Tx, records); err != nil {
			return err
		}
	}
	return u.Save([]store.Row{store.NewRow("judge.sample_results", "", result.JobID, result)})
}
