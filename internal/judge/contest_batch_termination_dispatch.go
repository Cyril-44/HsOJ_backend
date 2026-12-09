package judge

import (
	"context"
	"database/sql"

	"github.com/google/uuid"
)

const contestBatchTerminationSignalLimit = 256

// DispatchContestBatchTerminations delivers durable batch-stop callbacks. A
// failed callback leaves the batch pending; replay is safe because callers
// implement the callback with Redis SADD over the actual job UUIDs.
func (s *Service) DispatchContestBatchTerminations(ctx context.Context, signal func(context.Context, []uuid.UUID) error) error {
	if s.db == nil || signal == nil {
		return nil
	}
	for {
		var batchID uuid.UUID
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT b.id FROM judge.contest_batches b WHERE b.status='terminated' AND b.termination_signaled_at IS NULL ORDER BY b.created_at,b.id LIMIT 1`).Scan(&batchID)
		if err == sql.ErrNoRows {
			_ = tx.Commit()
			return nil
		}
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}

		rows, err := s.db.QueryContext(ctx, `SELECT e.job_id FROM judge.contest_batch_entries e JOIN judge.contest_batches b ON b.id=e.batch_id AND e.finished_at=b.terminated_at AND e.verdict='system_error' JOIN judge.outbox o ON o.id=e.job_id::text AND o.deleted_at IS NULL AND o.data->>'terminatedAt' IS NOT NULL WHERE e.batch_id=$1 ORDER BY e.job_id`, batchID)
		if err != nil {
			return err
		}
		jobs := make([]uuid.UUID, 0, contestBatchTerminationSignalLimit)
		for rows.Next() {
			var jobID uuid.UUID
			if err = rows.Scan(&jobID); err != nil {
				rows.Close()
				return err
			}
			jobs = append(jobs, jobID)
			if len(jobs) == contestBatchTerminationSignalLimit {
				if err = signal(ctx, jobs); err != nil {
					rows.Close()
					return err
				}
				jobs = make([]uuid.UUID, 0, contestBatchTerminationSignalLimit)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(jobs) > 0 {
			if err = signal(ctx, jobs); err != nil {
				return err
			}
		}
		// A concurrent dispatcher may have replayed these same SADDs. Stamping
		// is conditional and occurs only after every bounded callback succeeds.
		if _, err = s.db.ExecContext(ctx, `UPDATE judge.contest_batches SET termination_signaled_at=now() WHERE id=$1 AND status='terminated' AND termination_signaled_at IS NULL`, batchID); err != nil {
			return err
		}
	}
}
