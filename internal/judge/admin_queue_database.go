package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrJudgeJobNotActive = errors.New("judge job is not active")

const AdminTerminationMessage = "terminated by admin"

func finishAdminTerminatedRevision(revision *SubmissionRevision, now time.Time) {
	revision.Status = SubmissionStatusFailed
	revision.Verdict = "system_error"
	revision.VerdictCode = "system_error"
	revision.Message = AdminTerminationMessage
	revision.Score = 0
	revision.TotalTimeMS = 0
	revision.PeakMemoryKB = 0
	revision.CaseResults = nil
	revision.SubtaskResults = nil
	revision.CompileOutput = nil
	if revision.CompilationFinishedAt == nil {
		revision.CompilationFinishedAt = &now
		revision.CompilationStatus = "failed"
	}
	revision.FinishedAt = &now
	revision.partialCases = nil
	revision.Progress = nil
}

type AdminJudgeQueuePage struct {
	Items    []AdminJudgeQueueItem `json:"items"`
	Total    int                   `json:"total"`
	Page     int                   `json:"page"`
	PageSize int                   `json:"pageSize"`
	Queued   int                   `json:"queued"`
	Running  int                   `json:"running"`
}

type AdminJudgeQueueItem struct {
	JobID        uuid.UUID           `json:"jobId"`
	SubmissionID uuid.UUID           `json:"submissionId"`
	RevisionID   uuid.UUID           `json:"revisionId"`
	Status       string              `json:"status"`
	ProblemSlug  string              `json:"problemSlug"`
	ProblemTitle string              `json:"problemTitle"`
	Language     string              `json:"language"`
	CreatedAt    time.Time           `json:"createdAt"`
	PublishedAt  *time.Time          `json:"publishedAt,omitempty"`
	ContestID    *uuid.UUID          `json:"contestId,omitempty"`
	BatchID      *uuid.UUID          `json:"batchId,omitempty"`
	Progress     *SubmissionProgress `json:"progress,omitempty"`
}

type AdminJudgeTermination struct {
	JobID        uuid.UUID `json:"jobId"`
	SubmissionID uuid.UUID `json:"submissionId"`
	RevisionID   uuid.UUID `json:"revisionId"`
	Status       string    `json:"status"`
	VerdictCode  string    `json:"verdictCode"`
	Message      string    `json:"message"`
	FinishedAt   time.Time `json:"finishedAt"`
}

// AdminJudgeQueue reads only active durable submission revisions. It never
// selects or returns the job payload, which contains source code and files.
func (s *Service) AdminJudgeQueue(ctx context.Context, page, pageSize int, status string) (AdminJudgeQueuePage, error) {
	if s.db == nil {
		return AdminJudgeQueuePage{}, ErrJudgeUnavailable
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > 100 {
		pageSize = 100
	}
	if status != "" && status != "queued" && status != "running" {
		return AdminJudgeQueuePage{}, ErrInvalidSubmission
	}
	maxInt := int(^uint(0) >> 1)
	offset := maxInt
	if page-1 <= maxInt/pageSize {
		offset = (page - 1) * pageSize
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return AdminJudgeQueuePage{}, err
	}
	defer tx.Rollback()
	where := `s.deleted_at IS NULL AND r.deleted_at IS NULL AND r.data->'revision'->>'finishedAt' IS NULL AND r.data->'revision'->>'status' IN ('queued','running') AND EXISTS (SELECT 1 FROM judge.jobs j WHERE j.id=r.data->'revision'->>'jobId' AND j.parent_id=s.id AND j.deleted_at IS NULL)`
	args := []any{}
	if status != "" {
		args = append(args, status)
		where += fmt.Sprintf(" AND r.data->'revision'->>'status'=$%d", len(args))
	}
	var pageResult AdminJudgeQueuePage
	pageResult.Page, pageResult.PageSize = page, pageSize
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM judge.revisions r JOIN judge.submissions s ON s.id=r.parent_id WHERE `+where, args...).Scan(&pageResult.Total); err != nil {
		return AdminJudgeQueuePage{}, err
	}
	activeWhere := `s.deleted_at IS NULL AND r.deleted_at IS NULL AND r.data->'revision'->>'finishedAt' IS NULL AND r.data->'revision'->>'status' IN ('queued','running') AND EXISTS (SELECT 1 FROM judge.jobs j WHERE j.id=r.data->'revision'->>'jobId' AND j.parent_id=s.id AND j.deleted_at IS NULL)`
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE r.data->'revision'->>'status'='queued'),count(*) FILTER (WHERE r.data->'revision'->>'status'='running') FROM judge.revisions r JOIN judge.submissions s ON s.id=r.parent_id WHERE `+activeWhere).Scan(&pageResult.Queued, &pageResult.Running); err != nil {
		return AdminJudgeQueuePage{}, err
	}
	// Page the compact revision/submission metadata first. Only then look up
	// the small publishedAt marker from its matching outbox row.
	args = append(args, pageSize, offset)
	q := fmt.Sprintf(`WITH selected AS (
 SELECT s.id submission_id,r.id revision_id,r.data->'revision'->>'jobId' job_id,
 r.data->'revision'->>'status' status,s.data->'submission' submission,
 r.data->'revision' revision
 FROM judge.revisions r JOIN judge.submissions s ON s.id=r.parent_id
 WHERE %s ORDER BY (r.data->'revision'->>'createdAt')::timestamptz,s.id,r.id
 LIMIT $%d OFFSET $%d
) SELECT submission_id,revision_id,job_id,status,
 submission->>'problemSlug',submission->>'problemTitle',submission->>'language',
 (revision->>'createdAt')::timestamptz,NULLIF(submission->>'contestId','')::uuid,
 NULLIF(submission->>'batchId','')::uuid,revision->'progress',
 (SELECT o.data->>'publishedAt' FROM judge.outbox o WHERE o.id=selected.job_id AND o.deleted_at IS NULL AND o.data->>'terminatedAt' IS NULL)
 FROM selected ORDER BY (selected.revision->>'createdAt')::timestamptz,selected.submission_id,selected.revision_id`, where, len(args)-1, len(args))
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return AdminJudgeQueuePage{}, err
	}
	defer rows.Close()
	pageResult.Items = make([]AdminJudgeQueueItem, 0, pageSize)
	for rows.Next() {
		var item AdminJudgeQueueItem
		var jobID, subID, revID string
		var contest, batch sql.NullString
		var progressRaw []byte
		var published sql.NullString
		if err = rows.Scan(&subID, &revID, &jobID, &item.Status, &item.ProblemSlug, &item.ProblemTitle, &item.Language, &item.CreatedAt, &contest, &batch, &progressRaw, &published); err != nil {
			return AdminJudgeQueuePage{}, err
		}
		if item.JobID, err = uuid.Parse(jobID); err != nil {
			return AdminJudgeQueuePage{}, err
		}
		if item.SubmissionID, err = uuid.Parse(subID); err != nil {
			return AdminJudgeQueuePage{}, err
		}
		if item.RevisionID, err = uuid.Parse(revID); err != nil {
			return AdminJudgeQueuePage{}, err
		}
		if contest.Valid {
			id, e := uuid.Parse(contest.String)
			if e != nil {
				return AdminJudgeQueuePage{}, e
			}
			if id != uuid.Nil {
				item.ContestID = &id
			}
		}
		if batch.Valid {
			id, e := uuid.Parse(batch.String)
			if e != nil {
				return AdminJudgeQueuePage{}, e
			}
			if id != uuid.Nil {
				item.BatchID = &id
			}
		}
		if len(progressRaw) > 0 && string(progressRaw) != "null" {
			var p SubmissionProgress
			if json.Unmarshal(progressRaw, &p) == nil {
				item.Progress = &p
			}
		}
		if published.Valid {
			t, e := time.Parse(time.RFC3339Nano, published.String)
			if e == nil {
				item.PublishedAt = &t
			}
		}
		pageResult.Items = append(pageResult.Items, item)
	}
	if err = rows.Err(); err != nil {
		return AdminJudgeQueuePage{}, err
	}
	if err = tx.Commit(); err != nil {
		return AdminJudgeQueuePage{}, err
	}
	return pageResult, nil
}

// TerminateJudgeJob stops the exact durable attempt while holding the same
// advisory transaction lock used by result and progress writes.
func (s *Service) TerminateJudgeJob(ctx context.Context, actor, jobID uuid.UUID, reason string, signal func(context.Context, uuid.UUID) error) (AdminJudgeTermination, error) {
	if s.db == nil || actor == uuid.Nil || jobID == uuid.Nil || signal == nil {
		return AdminJudgeTermination{}, ErrJudgeUnavailable
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return AdminJudgeTermination{}, ErrInvalidSubmission
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return AdminJudgeTermination{}, err
	}
	var result AdminJudgeTermination
	err := s.runDatabaseContext(ctx, jobID.String(), actor, true, "TerminateJudgeJob", reason, func(rows *Service) error {
		sub := rows.items[rows.byJob[jobID]]
		if sub == nil {
			return ErrSubmissionNotFound
		}
		var raw []byte
		if err := rows.tx.QueryRowContext(ctx, `SELECT data FROM judge.outbox WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, jobID.String()).Scan(&raw); err == sql.ErrNoRows {
			return ErrJudgeJobNotActive
		} else if err != nil {
			return err
		}
		var entry queuedJob
		if err := json.Unmarshal(raw, &entry); err != nil {
			return err
		}
		if entry.Job.JobID != jobID.String() || entry.Job.SubmissionID != sub.ID.String() {
			return ErrJudgeJobNotActive
		}
		var revision *SubmissionRevision
		for i := range sub.revisions {
			if sub.revisions[i].JobID == jobID {
				revision = &sub.revisions[i]
				break
			}
		}
		if revision == nil {
			return ErrJudgeJobNotActive
		}
		if revision.FinishedAt != nil {
			if entry.TerminatedAt != nil && revision.Status == SubmissionStatusFailed && revision.VerdictCode == "system_error" && revision.Message == AdminTerminationMessage {
				result = AdminJudgeTermination{JobID: jobID, SubmissionID: sub.ID, RevisionID: revision.ID, Status: "failed", VerdictCode: "system_error", Message: AdminTerminationMessage, FinishedAt: *revision.FinishedAt}
				return nil
			}
			return ErrJudgeJobNotActive
		}
		if revision.Status != SubmissionStatusQueued && revision.Status != SubmissionStatusRunning {
			return ErrJudgeJobNotActive
		}
		if entry.TerminatedAt == nil {
			if err := signal(ctx, jobID); err != nil {
				return fmt.Errorf("signal judge termination: %w", ErrJudgeUnavailable)
			}
			now := time.Now().UTC()
			entry.TerminatedAt = &now
			raw, err := json.Marshal(entry)
			if err != nil {
				return err
			}
			if _, err = rows.tx.ExecContext(ctx, `UPDATE judge.outbox SET data=$2,updated_at=now() WHERE id=$1`, jobID.String(), raw); err != nil {
				return err
			}
		}
		now := *entry.TerminatedAt
		finishAdminTerminatedRevision(revision, now)
		sub.UpdatedAt = now
		if sub.BatchID != uuid.Nil && sub.CurrentRevisionID == revision.ID {
			if err := syncBatchSubmissionResult(rows.tx, sub); err != nil {
				return err
			}
		}
		result = AdminJudgeTermination{JobID: jobID, SubmissionID: sub.ID, RevisionID: revision.ID, Status: "failed", VerdictCode: "system_error", Message: AdminTerminationMessage, FinishedAt: now}
		return nil
	})
	if err != nil {
		return AdminJudgeTermination{}, err
	}
	if result.SubmissionID != uuid.Nil {
		s.publish(result.SubmissionID, LiveEvent{Type: "submission.updated"})
	}
	return result, nil
}
