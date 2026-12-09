package judge

import (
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
	if err := event.Validate(); err != nil {
		return ErrInvalidSubmission
	}
	if _, _, ok := streamPosition(version); !ok {
		return ErrInvalidSubmission
	}
	if s.db != nil {
		var submissionID uuid.UUID
		err := s.runDatabase(event.JobID, uuid.Nil, true, "ApplyProgress", "judge progress: "+event.Phase, func(rows *Service) error {
			jobID, e := uuid.Parse(event.JobID)
			if e != nil {
				return ErrInvalidSubmission
			}
			stored := rows.items[rows.byJob[jobID]]
			if stored == nil {
				return ErrSubmissionNotFound
			}
			if err := rows.ApplyProgress(version, event); err != nil {
				return err
			}
			// Publication means a worker can fetch the job; only an actual worker
			// progress message makes its batch entry actively running. Keep the
			// terminal batch guard so late progress cannot resurrect a stop.
			if stored.BatchID != uuid.Nil {
				if _, err := rows.tx.Exec(`UPDATE judge.contest_batches SET status='running' WHERE id=$1 AND status='queued'`, stored.BatchID); err != nil {
					return err
				}
				if _, err := rows.tx.Exec(`UPDATE judge.contest_batch_entries e SET status='running' FROM judge.contest_batches b WHERE e.submission_id=$1 AND e.batch_id=$2 AND e.status='queued' AND b.id=e.batch_id AND b.status IN ('queued','running')`, stored.ID, stored.BatchID); err != nil {
					return err
				}
			}
			submissionID = stored.ID
			return nil
		})
		if err == nil && submissionID != uuid.Nil {
			s.publish(submissionID, LiveEvent{Type: "submission.updated"})
		}
		return err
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
		if r.RunID != event.RunID || r.RevisionNo != event.Attempt {
			s.mu.Unlock()
			return ErrInvalidSubmission
		}
		if r.FinishedAt != nil || r.Progress != nil && !newerProgress(version, r.Progress.Version) {
			break
		}
		if event.Case != nil && (event.Case.CaseNo > len(r.ExpectedCaseIDs) || r.ExpectedCaseIDs[event.Case.CaseNo-1] != event.Case.CaseID) {
			s.mu.Unlock()
			return ErrInvalidSubmission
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
		if r.ID == stored.CurrentRevisionID {
			stored.UpdatedAt = time.Now().UTC()
		}
		changed = true
		break
	}
	id := stored.ID
	s.mu.Unlock()
	if changed {
		s.publish(id, LiveEvent{Type: "submission.updated"})
	}
	return nil
}
