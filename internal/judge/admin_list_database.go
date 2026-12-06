package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// adminListDatabase performs filtering, counting and bounded page selection in
// PostgreSQL. It reads only submission/current-revision metadata.
func (s *Service) adminListDatabase(q SubmissionQuery) ([]SubmissionView, int, error) {
	// Clamp here too: callers other than HTTP must not be able to request an
	// unbounded page or overflow the offset arithmetic.
	page, size := q.Page, q.PageSize
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 50
	}
	if size > 100 {
		size = 100
	}
	maxInt := int(^uint(0) >> 1)
	offset := maxInt
	if page-1 <= maxInt/size {
		offset = (page - 1) * size
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	args := []any{}
	param := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	w := []string{"s.deleted_at IS NULL", "s.data->'submission'->>'batchId' IS NULL"}
	if q.RestrictedAdmin {
		w = append(w, `(COALESCE(s.data->'submission'->>'contestId','') IN ('','00000000-0000-0000-0000-000000000000') OR EXISTS (
 SELECT 1 FROM contest.contests c
 WHERE c.id::text=s.data->'submission'->>'contestId' AND c.deleted_at IS NULL
 AND COALESCE(c.data->>'deletedAt','')=''
 AND (c.data->>'endsAt')::timestamptz<=now()))`)
	}
	if text := strings.ToLower(strings.TrimSpace(q.Q)); text != "" {
		p := param(text)
		w = append(w, "(strpos(lower(COALESCE(p.slug,s.data->'submission'->>'problemSlug')),"+p+")>0 OR strpos(lower(COALESCE(s.data->'submission'->>'problemTitle','')),"+p+")>0 OR starts_with(lower(s.id::text),"+p+"))")
	}
	if len(q.UserIDs) > 0 {
		ids := make([]string, 0, len(q.UserIDs))
		for _, id := range q.UserIDs {
			ids = append(ids, id.String())
		}
		w = append(w, "s.data->'submission'->>'userId'=ANY("+param(ids)+"::text[])")
	}
	if q.CreatedFrom != nil {
		w = append(w, "(s.data->'submission'->>'createdAt')::timestamptz >= "+param(q.CreatedFrom.UTC()))
	}
	if q.CreatedBefore != nil {
		w = append(w, "(s.data->'submission'->>'createdAt')::timestamptz < "+param(q.CreatedBefore.UTC()))
	}
	if len(q.Languages) > 0 {
		w = append(w, "s.data->'submission'->>'language'=ANY("+param(q.Languages)+"::text[])")
	}
	if len(q.Statuses) > 0 {
		// Admins see the full current verdict even when ordinary contest
		// participants would receive a compilation-only projection.
		status := `CASE
		 WHEN r.data->'revision'->>'status' IN ('queued','running') THEN r.data->'revision'->>'status'
		 ELSE COALESCE(NULLIF(r.data->'revision'->>'verdictCode',''), CASE lower(trim(r.data->'revision'->>'verdict'))
		   WHEN 'accepted' THEN 'accepted' WHEN 'wrong_answer' THEN 'wrong_answer'
		   WHEN 'time_limit' THEN 'time_limit_exceeded' WHEN 'time_limit_exceeded' THEN 'time_limit_exceeded' WHEN 'tle' THEN 'time_limit_exceeded'
		   WHEN 'memory_limit' THEN 'memory_limit_exceeded' WHEN 'memory_limit_exceeded' THEN 'memory_limit_exceeded' WHEN 'mle' THEN 'memory_limit_exceeded'
		   WHEN 'output_limit_exceeded' THEN 'output_limit_exceeded' WHEN 'ole' THEN 'output_limit_exceeded'
		   WHEN 'runtime_error' THEN 'runtime_error' WHEN 're' THEN 'runtime_error'
		   WHEN 'compile_error' THEN 'compile_error' WHEN 'ce' THEN 'compile_error'
		   WHEN 'uke' THEN 'uke' WHEN 'unknown_error' THEN 'uke'
		   WHEN 'skipped' THEN 'skipped' WHEN 'queued' THEN 'pending' WHEN 'compiling' THEN 'pending' WHEN 'running' THEN 'pending' WHEN 'pending' THEN 'pending'
		   ELSE 'system_error' END)
	 END`
		w = append(w, status+"=ANY("+param(q.Statuses)+"::text[])")
	}
	where := strings.Join(w, " AND ")
	var total int
	if err := tx.QueryRow("SELECT count(*) FROM judge.submissions s JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL LEFT JOIN problem.problems p ON p.id=NULLIF(s.data->'submission'->>'problemId','')::uuid WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	pageArgs := append([]any{}, args...)
	pageArgs = append(pageArgs, size, offset)
	rows, err := tx.Query(`SELECT jsonb_build_object(
	 'id',s.data->'submission'->'id','userId',s.data->'submission'->'userId',
	 'teamId',s.data->'submission'->'teamId','contestId',s.data->'submission'->'contestId',
	 'temporary',s.data->'submission'->'temporary','problemId',s.data->'submission'->'problemId',
	 'problemSlug',COALESCE(to_jsonb(p.slug),s.data->'submission'->'problemSlug'),
	 'problemTitle',s.data->'submission'->'problemTitle','language',s.data->'submission'->'language',
	 'codeBytes',COALESCE(NULLIF((s.data->'submission'->>'codeBytes')::bigint,0),octet_length(COALESCE(s.data->>'source',''))+octet_length(COALESCE(s.data->>'partnerSource',''))+COALESCE((SELECT sum((a->>'bytes')::bigint) FROM jsonb_array_elements(CASE WHEN jsonb_typeof(s.data->'answers')='array' THEN s.data->'answers' ELSE '[]'::jsonb END) a),0)),
	 'currentRevisionId',s.data->'submission'->'currentRevisionId',
	 'createdAt',s.data->'submission'->'createdAt','updatedAt',s.data->'submission'->'updatedAt'),
	 jsonb_build_object(
	 'resultVisibility',r.data->'revision'->'resultVisibility',
	 'compilationFinishedAt',r.data->'revision'->'compilationFinishedAt',
	 'compilationStatus',r.data->'revision'->'compilationStatus',
	 'id',r.data->'revision'->'id','revisionNo',r.data->'revision'->'revisionNo',
	 'trigger',r.data->'revision'->'trigger','status',r.data->'revision'->'status',
	 'verdict',r.data->'revision'->'verdict','verdictCode',r.data->'revision'->'verdictCode',
	 'score',r.data->'revision'->'score','maxScore',r.data->'revision'->'maxScore',
	 'totalTimeMs',r.data->'revision'->'totalTimeMs',
	 'maxTimeMs',GREATEST(COALESCE((r.data->'revision'->>'maxTimeMs')::bigint,0),COALESCE((
	   SELECT max(CASE WHEN c->>'timeMs' ~ '^[0-9]+$' THEN (c->>'timeMs')::bigint ELSE 0 END)
	   FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.data->'revision'->'cases')='array' THEN r.data->'revision'->'cases' ELSE '[]'::jsonb END) c),0)),
	 'peakMemoryKb',r.data->'revision'->'peakMemoryKb',
	 'createdAt',r.data->'revision'->'createdAt','finishedAt',r.data->'revision'->'finishedAt')
 FROM judge.submissions s JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL LEFT JOIN problem.problems p ON p.id=NULLIF(s.data->'submission'->>'problemId','')::uuid WHERE `+where+fmt.Sprintf(" ORDER BY (s.data->'submission'->>'createdAt')::timestamptz DESC,s.id DESC LIMIT $%d OFFSET $%d", len(args)+1, len(args)+2), pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]SubmissionView, 0)
	for rows.Next() {
		var sb, rb []byte
		var sub Submission
		var rev SubmissionRevision
		if err := rows.Scan(&sb, &rb); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal(sb, &sub); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal(rb, &rev); err != nil {
			return nil, 0, err
		}
		rev.CaseResults = nil
		rev.CompileOutput = nil
		rev.Progress = nil
		view := SubmissionView{Submission: sub, SourceAvailable: !q.RestrictedAdmin, CodePermission: "admin", CurrentRevision: rev, Revisions: []SubmissionRevision{rev}, ResultVisibility: "full", CaseFilesAvailable: !q.RestrictedAdmin, CanRejudge: !q.RestrictedAdmin}
		if q.RestrictedAdmin {
			view.CodePermission = "none"
		}
		out = append(out, view)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}
