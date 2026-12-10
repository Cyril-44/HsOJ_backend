package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hsoj/internal/store"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type SubmissionProgress struct {
	Phase     string `json:"phase"`
	Completed int    `json:"completed"`
	Total     int    `json:"total"`
	// Version is the durable stream position, used only to order snapshots.
	Version string `json:"version"`
}

func streamPosition(raw string) (uint64, uint64, bool) {
	parts := strings.Split(raw, "-")
	if len(parts) != 2 {
		return 0, 0, false
	}
	ms, e1 := strconv.ParseUint(parts[0], 10, 64)
	seq, e2 := strconv.ParseUint(parts[1], 10, 64)
	return ms, seq, e1 == nil && e2 == nil && (ms > 0 || seq > 0)
}
func newerProgress(next, previous string) bool {
	a, b, ok := streamPosition(next)
	if !ok {
		return false
	}
	if previous == "" {
		return true
	}
	c, d, ok := streamPosition(previous)
	return ok && (a > c || a == c && b > d)
}

func DecodeProgress(values map[string]any) (JobProgress, error) {
	if err := streamHeaders(values, MessageTypeJobProgress); err != nil {
		return JobProgress{}, err
	}
	raw, ok := values["payload"].(string)
	if !ok || len(raw) > 4096 {
		return JobProgress{}, ErrInvalidSubmission
	}
	var event JobProgress
	if err := decodeStrict(raw, &event); err != nil {
		return event, err
	}
	return event, event.Validate()
}

// ApplyProgress commits the live snapshot and its immutable row history before
// notifying SSE subscribers. Late/replayed messages cannot rewind a run.
func (s *Service) ApplyProgress(version string, event JobProgress) error {
	return s.ApplyProgressContext(context.Background(), version, event)
}
func (s *Service) ApplyProgressContext(ctx context.Context, version string, event JobProgress) error {
	if err := event.Validate(); err != nil {
		return ErrInvalidSubmission
	}
	if _, _, ok := streamPosition(version); !ok {
		return ErrInvalidSubmission
	}
	if s.db != nil {
		return s.applyProgressDatabase(ctx, []ProgressUpdate{{Version: version, Event: event}})
	}
	jobID, err := uuid.Parse(event.JobID)
	if err != nil {
		return ErrInvalidSubmission
	}
	s.mu.Lock()
	stored := s.items[s.byJob[jobID]]
	if stored == nil {
		s.mu.Unlock()
		return ErrSubmissionNotFound
	}
	changed := false
	for i := range stored.revisions {
		r := &stored.revisions[i]
		if r.JobID != jobID {
			continue
		}
		changed, err = advanceRevisionProgress(r, version, event)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		if changed && r.ID == stored.CurrentRevisionID {
			stored.UpdatedAt = time.Now().UTC()
		}
		break
	}
	id := stored.ID
	s.mu.Unlock()
	if changed {
		s.publish(id, LiveEvent{Type: "submission.updated"})
	}
	return nil
}

func advanceRevisionProgress(r *SubmissionRevision, version string, event JobProgress) (bool, error) {
	if r.RunID != event.RunID || r.RevisionNo != event.Attempt {
		return false, ErrInvalidSubmission
	}
	if r.FinishedAt != nil || r.Progress != nil && !newerProgress(version, r.Progress.Version) {
		return false, nil
	}
	if event.Case != nil && (event.Case.CaseNo > len(r.ExpectedCaseIDs) || r.ExpectedCaseIDs[event.Case.CaseNo-1] != event.Case.CaseID) {
		return false, ErrInvalidSubmission
	}
	if r.Progress == nil || event.Phase == ProgressCompiling {
		r.CaseResults = make([]CaseRecord, len(r.ExpectedCaseIDs))
		r.partialCases = nil
		for j, id := range r.ExpectedCaseIDs {
			record := CaseRecord{CaseID: id, CaseNo: j + 1, Status: "queued", Verdict: "queued", VerdictCode: "pending"}
			if r.scoreMeta != nil {
				if meta, ok := r.scoreMeta.Cases[id]; ok {
					max := meta.MaxScore
					record.MaxScore = &max
					record.GroupName = meta.GroupName
					record.GroupOrdinal = meta.GroupOrdinal
				}
			}
			r.CaseResults[j] = record
		}
	} else {
		r.CaseResults = append([]CaseRecord(nil), r.CaseResults...)
	}
	if event.Phase == ProgressCompiled && r.CompilationFinishedAt == nil {
		now := time.Now().UTC()
		r.CompilationFinishedAt, r.CompilationStatus = &now, "succeeded"
	}
	phase := "compiling"
	if r.CompilationFinishedAt != nil {
		phase = "judging"
	}
	if event.Case != nil {
		phase = "judging"
		c := event.Case
		record := &r.CaseResults[c.CaseNo-1]
		if event.Phase == ProgressCaseStarted {
			if record.Status == "queued" {
				record.Status, record.Verdict, record.VerdictCode = "running", "running", "pending"
			}
		} else {
			record.Status = "done"
			record.Verdict = normalizeVerdict(c.Verdict)
			record.VerdictCode = VerdictCode(c.Verdict)
			record.TimeMS, record.WallTimeMS, record.MemoryKB = c.TimeMS, c.WallTimeMS, c.MemoryKB
			record.StageATimeMS, record.StageBTimeMS = c.StageATimeMS, c.StageBTimeMS
			record.Score = c.Score
			if r.scoreMeta != nil && record.VerdictCode == "accepted" && c.Score < 100 {
				if r.partialCases == nil {
					r.partialCases = make(map[string]bool)
				}
				r.partialCases[c.CaseID] = true
			} else {
				delete(r.partialCases, c.CaseID)
			}
			if record.MaxScore != nil {
				record.Score = *record.MaxScore * c.Score / 100
			}
		}
	}
	progress := &SubmissionProgress{Phase: phase, Total: len(r.ExpectedCaseIDs), Version: version}
	r.TotalTimeMS, r.PeakMemoryKB = 0, 0
	points, verdicts := map[string]float64{}, map[string]string{}
	for _, c := range r.CaseResults {
		if c.Status == "done" {
			progress.Completed++
			r.TotalTimeMS += c.TimeMS
			if c.MemoryKB > r.PeakMemoryKB {
				r.PeakMemoryKB = c.MemoryKB
			}
		}
		points[c.CaseID], verdicts[c.CaseID] = c.Score, c.VerdictCode
	}
	r.Status, r.Verdict, r.VerdictCode = SubmissionStatusRunning, "running", "pending"
	r.Progress = progress
	if r.scoreMeta != nil {
		max := r.scoreMeta.TotalMax
		r.MaxScore = &max
		r.SubtaskResults = aggregateSubtasks(r.scoreMeta, points, verdicts, r.partialCases)
		r.Score = 0
		for _, g := range r.SubtaskResults {
			r.Score += g.Score
		}
	}
	return true, nil
}

// ApplyProgressBatch folds ordered stream updates for one job into a single
// durable snapshot while retaining every accepted testcase transition.
func (s *Service) ApplyProgressBatch(ctx context.Context, updates []ProgressUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	jobID := updates[0].Event.JobID
	for _, u := range updates {
		if u.Event.JobID != jobID || u.Event.Validate() != nil {
			return ErrInvalidSubmission
		}
		if _, _, ok := streamPosition(u.Version); !ok {
			return ErrInvalidSubmission
		}
	}
	if s.db != nil {
		return s.applyProgressDatabase(ctx, updates)
	}
	for _, u := range updates {
		if err := s.ApplyProgressContext(ctx, u.Version, u.Event); err != nil && !errors.Is(err, ErrInvalidSubmission) {
			return err
		}
	}
	return nil
}

// Worker progress touches one revision. Use the same transaction ordering as
// final results and termination, without loading source code or file artifacts.
func (s *Service) applyProgressDatabase(ctx context.Context, updates []ProgressUpdate) error {
	jobID := updates[0].Event.JobID
	// The terminal batch projection is committed atomically with its canonical
	// revision. Already-delivered worker events can be acknowledged immediately.
	if _, err := uuid.Parse(jobID); err != nil {
		return ErrInvalidSubmission
	}
	var terminal bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM judge.contest_batch_entries WHERE job_id=$1 AND status IN ('done','failed'))`, jobID).Scan(&terminal); err != nil {
		return err
	}
	if terminal {
		return nil
	}
	unit, err := store.BeginUnit(s.db, ctx, true, uuid.Nil, "ApplyProgress", "")
	if err != nil {
		return err
	}
	tx := unit.Tx
	defer tx.Rollback()
	var id uuid.UUID
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT j.parent_id,r.data FROM judge.jobs j JOIN judge.revisions r
		ON r.parent_id=j.parent_id AND r.deleted_at IS NULL AND r.data->'revision'->>'jobId'=j.id
		WHERE j.id=$1 AND j.deleted_at IS NULL`, jobID).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSubmissionNotFound
	}
	if err != nil {
		return err
	}
	var row revisionRow
	if err = json.Unmarshal(raw, &row); err != nil {
		return err
	}
	r := &row.Revision
	r.ExpectedCaseIDs, r.scoreMeta, r.partialCases = row.ExpectedCaseIDs, row.ScoreMeta, row.PartialCases
	first := r.Progress == nil
	changed := false
	for _, u := range updates {
		applied, e := advanceRevisionProgress(r, u.Version, u.Event)
		if e != nil {
			// A delayed attempt or mismatching case must not discard valid
			// updates that happen to share this delivery window.
			if len(updates) > 1 && errors.Is(e, ErrInvalidSubmission) {
				continue
			}
			return e
		}
		changed = changed || applied
	}
	if !changed {
		return nil
	}
	row.PartialCases = r.partialCases
	raw, err = json.Marshal(row)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE judge.revisions SET data=$3,updated_at=now() WHERE parent_id=$1 AND id=$2`, id.String(), r.ID.String(), raw); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE judge.submissions SET data=jsonb_set(data,'{submission,updatedAt}',to_jsonb(now())),updated_at=now()
		WHERE parent_id='' AND id=$1 AND data->'submission'->>'currentRevisionId'=$2`, id.String(), r.ID.String()); err != nil {
		return err
	}
	if first {
		_, err = tx.ExecContext(ctx, `WITH started AS (
			UPDATE judge.contest_batch_entries e SET status='running' FROM judge.contest_batches b
			WHERE e.job_id=$1 AND e.status='queued' AND b.id=e.batch_id AND b.status IN ('queued','running') RETURNING e.batch_id)
			UPDATE judge.contest_batches b SET status='running' FROM started WHERE b.id=started.batch_id AND b.status='queued'`, jobID)
		if err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.publish(id, LiveEvent{Type: "submission.updated"})
	return nil
}
