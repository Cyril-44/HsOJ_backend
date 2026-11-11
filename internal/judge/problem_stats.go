package judge

import (
	"database/sql"
	"github.com/google/uuid"
	"hsoj/internal/problem"
)

// ProblemReadStats aggregates current judgments for the requested page only.
// No submission sources, testcase rows, artifacts or historical runs are read.
func (s *Service) ProblemReadStats(actor uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]problem.ProblemStats, map[uuid.UUID]string, error) {
	stats := map[uuid.UUID]problem.ProblemStats{}
	statuses := map[uuid.UUID]string{}
	if s.db == nil {
		allStats, allStatuses := s.ProblemStats(), s.ProblemActorStatus(actor)
		for _, id := range ids {
			if v, ok := allStats[id]; ok {
				stats[id] = v
			}
			if v, ok := allStatuses[id]; ok {
				statuses[id] = v
			}
		}
		return stats, statuses, nil
	}
	if len(ids) == 0 {
		return stats, statuses, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = id.String()
	}
	rows, err := s.db.Query(`SELECT s.data->'submission'->>'problemId',count(*),
 count(*) FILTER (WHERE r.data->'revision'->>'verdictCode'='accepted'),
 bool_or(s.data->'submission'->>'userId'=$2 AND COALESCE(s.data->'submission'->>'teamId','00000000-0000-0000-0000-000000000000')='00000000-0000-0000-0000-000000000000'),
 bool_or(s.data->'submission'->>'userId'=$2 AND COALESCE(s.data->'submission'->>'teamId','00000000-0000-0000-0000-000000000000')='00000000-0000-0000-0000-000000000000' AND r.data->'revision'->>'verdictCode'='accepted')
 FROM judge.submissions s JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL
 WHERE s.deleted_at IS NULL AND COALESCE(s.data->'submission'->>'contestId','00000000-0000-0000-0000-000000000000')='00000000-0000-0000-0000-000000000000' AND s.data->'submission'->>'problemId'=ANY($1::text[]) AND r.data->'revision'->>'status' IN ('done','failed')
 GROUP BY s.data->'submission'->>'problemId'`, keys, actor.String())
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var stat problem.ProblemStats
		var attempted, solved bool
		if err := rows.Scan(&id, &stat.SubmissionCount, &stat.AcceptedCount, &attempted, &solved); err != nil {
			return nil, nil, err
		}
		stats[id] = stat
		if actor != uuid.Nil {
			if solved {
				statuses[id] = "solved"
			} else if attempted {
				statuses[id] = "attempted"
			}
		}
	}
	return stats, statuses, rows.Err()
}

// ProblemActorStatuses returns only the caller's solve state, without computing directory counts.
func (s *Service) ProblemActorStatuses(actor uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	if actor == uuid.Nil || len(ids) == 0 {
		return out, nil
	}
	if s.db == nil {
		all := s.ProblemActorStatus(actor)
		for _, id := range ids {
			if v, ok := all[id]; ok {
				out[id] = v
			}
		}
		return out, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = id.String()
	}
	rows, err := s.db.Query(`SELECT s.data->'submission'->>'problemId',bool_or(r.data->'revision'->>'verdictCode'='accepted') FROM judge.submissions s JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL WHERE s.deleted_at IS NULL AND COALESCE(s.data->'submission'->>'contestId','00000000-0000-0000-0000-000000000000')='00000000-0000-0000-0000-000000000000' AND COALESCE(s.data->'submission'->>'teamId','00000000-0000-0000-0000-000000000000')='00000000-0000-0000-0000-000000000000' AND s.data->'submission'->>'userId'=$2 AND s.data->'submission'->>'problemId'=ANY($1::text[]) AND r.data->'revision'->>'status' IN ('done','failed') GROUP BY s.data->'submission'->>'problemId'`, keys, actor.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var solved sql.NullBool
		if err = rows.Scan(&id, &solved); err != nil {
			return nil, err
		}
		if solved.Valid && solved.Bool {
			out[id] = "solved"
		} else {
			out[id] = "attempted"
		}
	}
	return out, rows.Err()
}
