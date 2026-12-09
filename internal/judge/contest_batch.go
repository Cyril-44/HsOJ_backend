package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/store"
)

var (
	ErrContestBatchUnsupported = errors.New("contest batch does not support this problem type")
	ErrContestBatchLimit       = errors.New("contest batch capacity reached")
	ErrContestBatchCaseLimit   = errors.New("contest batch case limit exceeded")
	ErrContestBatchQueueFull   = errors.New("contest batch preparation queue is full")
	ErrContestBatchSourceLimit = errors.New("contest batch source limit exceeded")
	ErrContestBatchConflict    = errors.New("contest changed while batch jobs were being prepared")
)

const (
	contestBatchMaxSourceBytes = 32 << 20
	contestBatchActivePerOwner = 2
	contestBatchActiveGlobal   = 10
	contestBatchQueuedPerOwner = 20
	contestBatchQueuedGlobal   = 100
	contestBatchLogLimit       = 100
)

type ContestBatchSource struct {
	Contestant string
	Label      string
	Code       string
	Problem    problem.ProblemDetail
	Testdata   problem.TestDataRevision
}

type ContestBatchLog struct {
	Cursor       int64      `json:"cursor"`
	Kind         string     `json:"kind"`
	SubmissionID *uuid.UUID `json:"submissionId,omitempty"`
	Path         string     `json:"path,omitempty"`
	Reason       string     `json:"reason,omitempty"`
	Contestant   string     `json:"contestant"`
	Label        string     `json:"label"`
	Verdict      string     `json:"verdict"`
	Score        float64    `json:"score"`
	MaxScore     float64    `json:"maxScore"`
	FinishedAt   *time.Time `json:"finishedAt"`
}

type ContestBatchView struct {
	ID                   uuid.UUID                     `json:"id"`
	ContestID            uuid.UUID                     `json:"contestId"`
	Name                 string                        `json:"name"`
	CreatedAt            time.Time                     `json:"createdAt"`
	TerminatedAt         *time.Time                    `json:"terminatedAt,omitempty"`
	CanTerminate         bool                          `json:"canTerminate"`
	TotalContestants     int                           `json:"totalContestants"`
	RemainingContestants int                           `json:"remainingContestants"`
	TotalSolutions       int                           `json:"totalSolutions"`
	RemainingSolutions   int                           `json:"remainingSolutions"`
	TotalProblems        int                           `json:"totalProblems"`
	SkippedCount         int                           `json:"skippedCount"`
	RemainingProblems    int                           `json:"remainingProblems"`
	Status               string                        `json:"status"`
	Preparation          *ContestBatchPreparation      `json:"preparation,omitempty"`
	Logs                 []ContestBatchLog             `json:"logs"`
	NextCursor           int64                         `json:"nextCursor"`
	HasMore              bool                          `json:"hasMore"`
	ProblemLabels        []string                      `json:"problemLabels"`
	ProblemProgress      []ContestBatchProblemProgress `json:"problemProgress"`
	ActivePrograms       []ContestBatchActiveProgram   `json:"activePrograms"`
	Entries              []ContestBatchEntryResult     `json:"entries"`
}

type ContestBatchPreparationError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

type ContestBatchPreparation struct {
	Phase      string                        `json:"phase"`
	Completed  int                           `json:"completed"`
	Total      int                           `json:"total"`
	FileIndex  int                           `json:"fileIndex"`
	FileCount  int                           `json:"fileCount"`
	Bytes      int64                         `json:"bytes"`
	TotalBytes int64                         `json:"totalBytes"`
	Error      *ContestBatchPreparationError `json:"error,omitempty"`
}

type ContestBatchUpload struct {
	ID             uuid.UUID
	OwnerID        uuid.UUID
	ContestID      uuid.UUID
	InputID        uuid.UUID
	ContentType    string
	Size           int64
	ConfigRevision int
	LeaseID        uuid.UUID
}

type ContestBatchListItem struct {
	ContestBatchView
	OwnerName string `json:"ownerName"`
}

type ContestBatchProblemProgress struct {
	Label     string `json:"label"`
	Completed int    `json:"completed"`
	Running   int    `json:"running"`
	Total     int    `json:"total"`
}

// ContestBatchActiveProgram is a bounded, redacted projection of canonical
// submission progress for programs that are currently being judged.
type ContestBatchActiveProgram struct {
	Contestant   string     `json:"contestant"`
	Label        string     `json:"label"`
	SubmissionID *uuid.UUID `json:"submissionId,omitempty"`
	Phase        string     `json:"phase"`
	Completed    int        `json:"completed"`
	Total        int        `json:"total"`
	StartedAt    *time.Time `json:"startedAt,omitempty"`
}

type ContestBatchEntryResult struct {
	Contestant   string     `json:"contestant"`
	Label        string     `json:"label"`
	SubmissionID *uuid.UUID `json:"submissionId,omitempty"`
	Status       string     `json:"status"`
	Verdict      string     `json:"verdict"`
	Score        float64    `json:"score"`
	MaxScore     float64    `json:"maxScore"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
}

type contestBatchEntry struct {
	ID                 uuid.UUID
	BatchID            uuid.UUID
	SubmissionID       uuid.UUID
	Contestant         string
	Label              string
	JobID              uuid.UUID
	RevisionID         uuid.UUID
	TestdataRevisionID uuid.UUID
	ExpectedCaseIDs    []string
	ScoreSnapshot      *contestBatchScoreSnapshot
	Status             string
	Verdict            string
	Score              float64
	MaxScore           float64
	FinishedAt         *time.Time
}

type contestBatchCaseScore struct {
	GroupName    string
	GroupOrdinal int
	MaxScore     float64
}

// Batch results need only scoring metadata. Keep test bytes and storage UUIDs
// out of the batch aggregate rows and its read path.
type contestBatchScoreSnapshot struct {
	TotalMax float64
	Cases    map[string]contestBatchCaseScore
	Groups   []scoreGroupMeta
}

func batchScoreSnapshot(snapshot *scoreSnapshot) *contestBatchScoreSnapshot {
	if snapshot == nil {
		return nil
	}
	result := &contestBatchScoreSnapshot{TotalMax: snapshot.TotalMax, Cases: make(map[string]contestBatchCaseScore, len(snapshot.Cases)), Groups: append([]scoreGroupMeta(nil), snapshot.Groups...)}
	for id, meta := range snapshot.Cases {
		result.Cases[id] = contestBatchCaseScore{GroupName: meta.GroupName, GroupOrdinal: meta.GroupOrdinal, MaxScore: meta.MaxScore}
	}
	return result
}

// CreateContestBatch builds all jobs before taking the short database write lock.
// revalidate checks contest authorization and the current label/problem mapping
// immediately before the durable batch and standard outbox rows are committed.
type ContestBatchSkip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

func (s *Service) CreateContestBatch(ctx context.Context, actor, contestID uuid.UUID, sources []ContestBatchSource, skipped []ContestBatchSkip, problemLabels []string, revalidate func() error) (ContestBatchView, error) {
	return s.createContestBatch(ctx, actor, contestID, uuid.New(), nil, sources, skipped, problemLabels, revalidate)
}

func (s *Service) createContestBatch(ctx context.Context, actor, contestID, batchID uuid.UUID, upload *ContestBatchUpload, sources []ContestBatchSource, skipped []ContestBatchSkip, problemLabels []string, revalidate func() error) (ContestBatchView, error) {
	if s.db == nil || actor == uuid.Nil || contestID == uuid.Nil || revalidate == nil || (len(sources) == 0 && len(skipped) == 0) {
		return ContestBatchView{}, ErrInvalidSubmission
	}
	bytes, cases := 0, 0
	for _, source := range sources {
		bytes += len(source.Code)
		cases += countCases(source.Testdata)
		if bytes > contestBatchMaxSourceBytes {
			return ContestBatchView{}, ErrContestBatchSourceLimit
		}
		if cases > 1_000_000_000 {
			return ContestBatchView{}, ErrContestBatchCaseLimit
		}
	}
	var owned, global int
	if len(sources) > 0 && upload == nil {
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE owner_id=$1),count(*) FROM judge.contest_batches WHERE status IN ('queued','running')`, actor).Scan(&owned, &global); err != nil {
			return ContestBatchView{}, err
		}
		if owned >= contestBatchActivePerOwner || global >= contestBatchActiveGlobal {
			return ContestBatchView{}, ErrContestBatchLimit
		}
	}
	for i := range skipped {
		skipped[i].Reason = strings.TrimSpace(skipped[i].Reason)
		if skipped[i].Path == "" || skipped[i].Reason == "" {
			return ContestBatchView{}, ErrInvalidSubmission
		}
	}
	now := time.Now().UTC()
	sources = orderContestBatchSources(sources, problemLabels)
	entries := make([]contestBatchEntry, 0, len(sources))
	jobs := make([]queuedJob, 0, len(sources))
	prepared := make([]*StoredSubmission, 0, len(sources))
	lastProgress := time.Now()
	if upload != nil {
		if err := s.UpdateContestBatchPreparation(ctx, *upload, ContestBatchPreparation{Phase: "building", Total: len(sources), FileCount: len(sources)}); err != nil {
			return ContestBatchView{}, err
		}
	}
	for i, source := range sources {
		label := strings.TrimSpace(source.Label)
		contestant := strings.TrimSpace(source.Contestant)
		if label == "" || contestant == "" {
			return ContestBatchView{}, ErrInvalidSubmission
		}
		detail, ready := problem.PublishedDetail(source.Problem)
		if !ready || detail.CurrentRevision.TypeCode == "output_only" {
			return ContestBatchView{}, ErrContestBatchUnsupported
		}
		config, parseErr := problem.ParseJudgeConfig(detail.CurrentRevision.TypeConfig)
		if parseErr != nil || problem.ValidateJudgeConfig(detail.CurrentRevision.TypeCode, config) != nil {
			return ContestBatchView{}, ErrJudgeConfigInvalid
		}
		if config.Communication != nil && config.Communication.Mode == "dual_source" {
			return ContestBatchView{}, ErrContestBatchUnsupported
		}
		if source.Testdata.PublishedAt == nil || countCases(source.Testdata) == 0 {
			return ContestBatchView{}, ErrTestdataUnpublished
		}
		language := newestEnabledCPP(detail.Languages)
		if language == "" {
			return ContestBatchView{}, ErrUnsupportedLanguage
		}
		stored, job, buildErr := s.prepareSubmission(ctx, SubmissionInput{Actor: actor, ProblemSlug: detail.Slug, Language: language, SourceText: source.Code}, detail, source.Testdata, nil, batchID, false, false, now)
		if buildErr != nil {
			return ContestBatchView{}, buildErr
		}
		stored.Submission.BatchContestant = contestant
		revision := stored.currentRevision()
		scoreMeta := batchScoreSnapshot(revision.scoreMeta)
		entry := contestBatchEntry{ID: uuid.New(), BatchID: batchID, SubmissionID: stored.ID, Contestant: contestant, Label: label, JobID: revision.JobID, RevisionID: detail.CurrentRevision.ID, TestdataRevisionID: source.Testdata.ID, ExpectedCaseIDs: revision.ExpectedCaseIDs, ScoreSnapshot: scoreMeta, Status: "queued", MaxScore: scoreMeta.TotalMax}
		entries = append(entries, entry)
		jobs = append(jobs, queuedJob{Job: job, BatchID: batchID.String()})
		prepared = append(prepared, stored)
		if upload != nil && (i == len(sources)-1 || (i+1)%10 == 0 || time.Since(lastProgress) >= 500*time.Millisecond) {
			if err := s.UpdateContestBatchPreparation(ctx, *upload, ContestBatchPreparation{Phase: "building", Completed: i + 1, Total: len(sources), FileIndex: i + 1, FileCount: len(sources)}); err != nil {
				return ContestBatchView{}, err
			}
			lastProgress = time.Now()
		}
	}
	if upload != nil {
		if err := s.UpdateContestBatchPreparation(ctx, *upload, ContestBatchPreparation{Phase: "committing", Completed: len(sources), Total: len(sources), FileCount: len(sources)}); err != nil {
			return ContestBatchView{}, err
		}
	}
	unit, err := store.BeginUnit(s.db, ctx, true, actor, "contest_batch_create", "")
	if err != nil {
		return ContestBatchView{}, err
	}
	defer unit.Tx.Rollback()
	if len(sources) > 0 && upload == nil {
		owned, global = 0, 0
		if err := unit.Tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE owner_id=$1),count(*) FROM judge.contest_batches WHERE status IN ('queued','running')`, actor).Scan(&owned, &global); err != nil {
			return ContestBatchView{}, err
		}
		if owned >= contestBatchActivePerOwner || global >= contestBatchActiveGlobal {
			return ContestBatchView{}, ErrContestBatchLimit
		}
	}
	if err := lockContestBatchInputs(ctx, unit.Tx, actor, contestID, sources); err != nil {
		return ContestBatchView{}, err
	}
	if err := revalidate(); err != nil {
		return ContestBatchView{}, err
	}
	status := "queued"
	if len(entries) == 0 {
		status = "done"
	}
	if problemLabels == nil {
		problemLabels = []string{}
	}
	labelsJSON, err := json.Marshal(problemLabels)
	if err != nil {
		return ContestBatchView{}, err
	}
	if upload == nil {
		_, err = unit.Tx.ExecContext(ctx, `INSERT INTO judge.contest_batches(id,contest_id,owner_id,created_at,status,total_solutions,total_contestants,total_problems,skipped_count,problem_labels) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb)`, batchID, contestID.String(), actor, now, status, len(entries), distinctBatchValues(entries, func(e contestBatchEntry) string { return e.Contestant }), distinctBatchValues(entries, func(e contestBatchEntry) string { return e.Label }), len(skipped), string(labelsJSON))
	} else {
		var result sql.Result
		result, err = unit.Tx.ExecContext(ctx, `UPDATE judge.contest_batches b SET status=$4,total_solutions=$5,total_contestants=$6,total_problems=$7,skipped_count=$8,problem_labels=$9::jsonb FROM judge.contest_batch_uploads u WHERE b.id=$1 AND b.owner_id=$2 AND b.contest_id=$3 AND b.status='preparing' AND u.batch_id=b.id AND u.lease_id=$10 AND u.lease_expires_at>now()`, batchID, actor, contestID.String(), status, len(entries), distinctBatchValues(entries, func(e contestBatchEntry) string { return e.Contestant }), distinctBatchValues(entries, func(e contestBatchEntry) string { return e.Label }), len(skipped), string(labelsJSON), upload.LeaseID)
		if err == nil {
			var n int64
			n, err = result.RowsAffected()
			if err == nil && n != 1 {
				err = ErrContestBatchConflict
			}
		}
	}
	if err != nil {
		return ContestBatchView{}, err
	}
	if len(skipped) > 0 {
		type skipRow struct {
			Path   string `json:"path"`
			Reason string `json:"reason"`
		}
		payloadRows := make([]skipRow, len(skipped))
		for i, item := range skipped {
			payloadRows[i] = skipRow{Path: item.Path, Reason: item.Reason}
		}
		payload, err := json.Marshal(payloadRows)
		if err != nil {
			return ContestBatchView{}, err
		}
		if _, err := unit.Tx.ExecContext(ctx, `INSERT INTO judge.contest_batch_skips(batch_id,path,reason,finished_at,cursor) SELECT $2,v.item->>'path',v.item->>'reason',$3,nextval('judge.contest_batch_log_cursor') FROM jsonb_array_elements($1::jsonb) WITH ORDINALITY AS v(item,ord) ORDER BY v.ord`, string(payload), batchID, now); err != nil {
			return ContestBatchView{}, err
		}
	}
	for _, entry := range entries {
		caseIDsJSON, err := json.Marshal(entry.ExpectedCaseIDs)
		if err != nil {
			return ContestBatchView{}, err
		}
		scoreJSON, err := json.Marshal(entry.ScoreSnapshot)
		if err != nil {
			return ContestBatchView{}, err
		}
		if _, err := unit.Tx.ExecContext(ctx, `INSERT INTO judge.contest_batch_entries(id,batch_id,contestant,label,job_id,revision_id,testdata_revision_id,expected_case_ids,score_snapshot,status,max_score,submission_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9::jsonb,'queued',$10,$11)`, entry.ID, batchID, entry.Contestant, entry.Label, entry.JobID, entry.RevisionID, entry.TestdataRevisionID, string(caseIDsJSON), string(scoreJSON), entry.MaxScore, entry.SubmissionID); err != nil {
			return ContestBatchView{}, err
		}
	}
	canonical := NewService(s.problems, s.identities)
	canonical.items = make(map[uuid.UUID]*StoredSubmission, len(prepared))
	for _, stored := range prepared {
		canonical.items[stored.ID] = stored
	}
	canonical.pendingJobs = jobs
	if err := unit.SaveWithinTransaction(canonical.databaseRows()); err != nil {
		return ContestBatchView{}, err
	}
	var contestName string
	if err := unit.Tx.QueryRowContext(ctx, `SELECT COALESCE(data->>'name','') FROM contest.contests WHERE id=$1`, contestID.String()).Scan(&contestName); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ContestBatchView{}, err
	}
	if err := unit.Tx.Commit(); err != nil {
		return ContestBatchView{}, err
	}
	totalContestants := distinctBatchValues(entries, func(e contestBatchEntry) string { return e.Contestant })
	totalProblems := distinctBatchValues(entries, func(e contestBatchEntry) string { return e.Label })
	return ContestBatchView{
		ID: batchID, ContestID: contestID, Name: contestName, CreatedAt: now,
		TotalContestants: totalContestants, RemainingContestants: totalContestants,
		TotalSolutions: len(entries), RemainingSolutions: len(entries),
		TotalProblems: totalProblems, RemainingProblems: totalProblems,
		Status: status, SkippedCount: len(skipped), Logs: []ContestBatchLog{},
		ProblemLabels:   append([]string{}, problemLabels...),
		ProblemProgress: buildInitialProblemProgress(problemLabels, entries),
		ActivePrograms:  []ContestBatchActiveProgram{},
		Entries:         buildInitialEntryResults(entries),
	}, nil
}

func orderContestBatchSources(sources []ContestBatchSource, problemLabels []string) []ContestBatchSource {
	ordered := append([]ContestBatchSource(nil), sources...)
	labelOrder := buildLabelOrder(problemLabels)
	sort.SliceStable(ordered, func(i, j int) bool {
		li := strings.TrimSpace(ordered[i].Label)
		lj := strings.TrimSpace(ordered[j].Label)
		ri, okI := labelRank(labelOrder, li)
		rj, okJ := labelRank(labelOrder, lj)
		if okI != okJ {
			return okI
		}
		if okI && ri != rj {
			return ri < rj
		}
		if foldCmp := strings.Compare(strings.ToLower(li), strings.ToLower(lj)); foldCmp != 0 {
			return foldCmp < 0
		}
		ci := strings.TrimSpace(ordered[i].Contestant)
		cj := strings.TrimSpace(ordered[j].Contestant)
		if cCmp := strings.Compare(strings.ToLower(ci), strings.ToLower(cj)); cCmp != 0 {
			return cCmp < 0
		}
		return ci < cj
	})
	return ordered
}

func buildLabelOrder(labels []string) map[string]int {
	order := make(map[string]int, len(labels)*2)
	for i, l := range labels {
		if _, ok := order[l]; !ok {
			order[l] = i
		}
		fold := strings.ToLower(l)
		if _, ok := order[fold]; !ok {
			order[fold] = i
		}
	}
	return order
}

func labelRank(order map[string]int, label string) (int, bool) {
	if idx, ok := order[label]; ok {
		return idx, true
	}
	idx, ok := order[strings.ToLower(label)]
	return idx, ok
}

func buildInitialProblemProgress(problemLabels []string, entries []contestBatchEntry) []ContestBatchProblemProgress {
	counts := make(map[string]int, len(problemLabels))
	for _, e := range entries {
		counts[strings.ToLower(e.Label)]++
	}
	out := make([]ContestBatchProblemProgress, 0, len(problemLabels))
	seen := make(map[string]bool, len(problemLabels))
	for _, label := range problemLabels {
		fold := strings.ToLower(label)
		if seen[fold] {
			continue
		}
		seen[fold] = true
		out = append(out, ContestBatchProblemProgress{Label: label, Total: counts[fold]})
	}
	return out
}

func buildInitialEntryResults(entries []contestBatchEntry) []ContestBatchEntryResult {
	limit := min(len(entries), 5000)
	out := make([]ContestBatchEntryResult, 0, limit)
	for i := 0; i < limit; i++ {
		e := entries[i]
		out = append(out, ContestBatchEntryResult{
			Contestant: e.Contestant,
			Label:      e.Label,
			Status:     e.Status,
			Verdict:    "queued",
			Score:      0,
			MaxScore:   e.MaxScore,
		})
	}
	return out
}

func lockContestBatchInputs(ctx context.Context, tx *sql.Tx, actor, contestID uuid.UUID, sources []ContestBatchSource) error {
	lock := func(query string, args ...any) error {
		var id string
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&id); err != nil {
			if state, ok := err.(interface{ SQLState() string }); ok && state.SQLState() == "55P03" {
				return ErrContestBatchConflict
			}
			if errors.Is(err, sql.ErrNoRows) {
				return ErrSubmissionForbidden
			}
			return err
		}
		return nil
	}
	if err := lock(`SELECT id::text FROM auth.users WHERE id=$1 AND is_active FOR SHARE NOWAIT`, actor); err != nil {
		return err
	}
	if err := lock(`SELECT id FROM contest.contests WHERE id=$1 AND deleted_at IS NULL FOR SHARE NOWAIT`, contestID.String()); err != nil {
		return err
	}
	problems := map[uuid.UUID]bool{}
	for _, source := range sources {
		if source.Problem.ID != uuid.Nil {
			problems[source.Problem.ID] = true
		}
	}
	ids := make([]uuid.UUID, 0, len(problems))
	for id := range problems {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	for _, id := range ids {
		if err := lock(`SELECT id::text FROM problem.problems WHERE id=$1 AND deleted_at IS NULL FOR SHARE NOWAIT`, id); err != nil {
			return err
		}
	}
	return nil
}

func newestEnabledCPP(languages []problem.ProblemLanguage) string {
	best := ""
	bestVersion := -1
	for _, language := range languages {
		ref := strings.ToLower(strings.TrimSpace(language.Ref()))
		if !strings.HasPrefix(ref, "cpp/") {
			continue
		}
		version, err := strconv.Atoi(strings.TrimPrefix(ref, "cpp/"))
		if err != nil {
			continue
		}
		if version > bestVersion {
			best, bestVersion = ref, version
		}
	}
	return best
}

func distinctBatchValues(entries []contestBatchEntry, get func(contestBatchEntry) string) int {
	seen := map[string]bool{}
	for _, entry := range entries {
		seen[get(entry)] = true
	}
	return len(seen)
}

func (s *Service) ContestBatches(ctx context.Context, actor, contestID uuid.UUID, manage bool, page, pageSize int) ([]ContestBatchListItem, int, error) {
	if s.db == nil || actor == uuid.Nil || contestID == uuid.Nil || page < 1 || pageSize < 1 || pageSize > 100 {
		return nil, 0, ErrJudgeUnavailable
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM judge.contest_batches b WHERE b.contest_id=$1 AND ($2::boolean OR b.owner_id=$3)`, contestID.String(), manage, actor).Scan(&total); err != nil {
		return nil, 0, err
	}
	offset, hasPage := adminBatchPageOffset(page, pageSize, total)
	if !hasPage {
		if err := tx.Commit(); err != nil {
			return nil, 0, err
		}
		return []ContestBatchListItem{}, total, nil
	}
	rows, err := tx.QueryContext(ctx, `
SELECT b.id,COALESCE(NULLIF(btrim(b.name),''),COALESCE(c.data->>'name','')),b.created_at,b.status,b.total_contestants,b.total_solutions,b.total_problems,
       e.remaining_solutions,e.remaining_contestants,e.remaining_problems,b.skipped_count,u.display_name,b.preparation,b.terminated_at,b.owner_id
FROM (
    SELECT id FROM judge.contest_batches
    WHERE contest_id=$1 AND ($2::boolean OR owner_id=$3)
    ORDER BY created_at DESC,id DESC LIMIT $4 OFFSET $5
) pageb
JOIN judge.contest_batches b ON b.id=pageb.id
JOIN contest.contests c ON c.id=b.contest_id
JOIN auth.users u ON u.id=b.owner_id
CROSS JOIN LATERAL (
    SELECT COUNT(*) FILTER(WHERE status NOT IN ('done','failed')) AS remaining_solutions,
           COUNT(DISTINCT contestant) FILTER(WHERE status NOT IN ('done','failed')) AS remaining_contestants,
           COUNT(DISTINCT label) FILTER(WHERE status NOT IN ('done','failed')) AS remaining_problems
    FROM judge.contest_batch_entries WHERE batch_id=b.id
) e
ORDER BY b.created_at DESC,b.id DESC`, contestID.String(), manage, actor, pageSize, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []ContestBatchListItem{}
	for rows.Next() {
		var item ContestBatchListItem
		view := &item.ContestBatchView
		var prepRaw []byte
		var ownerID uuid.UUID
		if err := rows.Scan(&view.ID, &view.Name, &view.CreatedAt, &view.Status, &view.TotalContestants, &view.TotalSolutions, &view.TotalProblems, &view.RemainingSolutions, &view.RemainingContestants, &view.RemainingProblems, &view.SkippedCount, &item.OwnerName, &prepRaw, &view.TerminatedAt, &ownerID); err != nil {
			return nil, 0, err
		}
		view.CanTerminate = (manage || ownerID == actor) && (view.Status == "preparing" || view.Status == "queued" || view.Status == "running")
		if view.Status == "preparing" || view.Status == "failed" {
			view.Preparation = &ContestBatchPreparation{}
			if err := json.Unmarshal(prepRaw, view.Preparation); err != nil {
				return nil, 0, err
			}
		}
		view.ContestID = contestID
		view.Logs = []ContestBatchLog{}
		view.ProblemLabels = []string{}
		view.ProblemProgress = []ContestBatchProblemProgress{}
		view.ActivePrograms = []ContestBatchActiveProgram{}
		view.Entries = []ContestBatchEntryResult{}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func normalizeContestBatchName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if utf8.RuneCountInString(trimmed) > 120 {
		return "", ErrInvalidSubmission
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", ErrInvalidSubmission
		}
	}
	return trimmed, nil
}

func (s *Service) RenameContestBatch(ctx context.Context, actor, contestID, batchID uuid.UUID, name string, manage bool) (ContestBatchView, error) {
	if s.db == nil || actor == uuid.Nil || contestID == uuid.Nil || batchID == uuid.Nil {
		return ContestBatchView{}, ErrInvalidSubmission
	}
	trimmed, err := normalizeContestBatchName(name)
	if err != nil {
		return ContestBatchView{}, err
	}
	unit, err := store.BeginUnit(s.db, ctx, true, actor, "contest_batch_rename", "")
	if err != nil {
		return ContestBatchView{}, err
	}
	defer unit.Tx.Rollback()
	result, err := unit.Tx.ExecContext(ctx, `UPDATE judge.contest_batches SET name=$1 WHERE id=$2 AND contest_id=$3 AND ($4::boolean OR owner_id=$5)`, trimmed, batchID, contestID.String(), manage, actor)
	if err != nil {
		return ContestBatchView{}, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return ContestBatchView{}, err
	}
	if rows == 0 {
		return ContestBatchView{}, ErrSubmissionNotFound
	}
	view, err := loadContestBatchView(ctx, unit.Tx, actor, contestID, batchID, 0, manage)
	if err != nil {
		return ContestBatchView{}, err
	}
	if err := unit.Tx.Commit(); err != nil {
		return ContestBatchView{}, err
	}
	return view, nil
}

// TerminateContestBatch atomically stops every unfinished revision in a batch.
// The HTTP layer supplies manage only after checking the contest management ACL.
func (s *Service) TerminateContestBatch(ctx context.Context, actor, contestID, batchID uuid.UUID, manage bool, reason string) (ContestBatchView, error) {
	if s.db == nil || actor == uuid.Nil || contestID == uuid.Nil || batchID == uuid.Nil {
		return ContestBatchView{}, ErrInvalidSubmission
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ContestBatchView{}, ErrInvalidSubmission
	}
	unit, err := store.BeginUnit(s.db, ctx, true, actor, "contest_batch_terminate", reason)
	if err != nil {
		return ContestBatchView{}, err
	}
	defer unit.Tx.Rollback()
	var status string
	err = unit.Tx.QueryRowContext(ctx, `SELECT status FROM judge.contest_batches WHERE id=$1 AND contest_id=$2 AND ($3::boolean OR owner_id=$4) FOR UPDATE`, batchID, contestID.String(), manage, actor).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return ContestBatchView{}, ErrSubmissionNotFound
	}
	if err != nil {
		return ContestBatchView{}, err
	}
	if status != "terminated" {
		if status != "preparing" && status != "queued" && status != "running" {
			return ContestBatchView{}, ErrContestBatchNotActive
		}
		now := time.Now().UTC()
		// First mark the batch terminal; every preparation lease/finalizer and
		// dispatcher subsequently observes a state that cannot be advanced.
		if _, err = unit.Tx.ExecContext(ctx, `UPDATE judge.contest_batches SET status='terminated',terminated_at=$2 WHERE id=$1`, batchID, now); err != nil {
			return ContestBatchView{}, err
		}
		if _, err = unit.Tx.ExecContext(ctx, `UPDATE judge.outbox o SET data=jsonb_set(o.data,'{terminatedAt}',to_jsonb($2::text),true),updated_at=now() FROM judge.contest_batch_entries e WHERE e.batch_id=$1 AND e.status IN ('queued','running') AND o.id=e.job_id::text AND o.deleted_at IS NULL AND o.data->>'terminatedAt' IS NULL`, batchID, now.Format(time.RFC3339Nano)); err != nil {
			return ContestBatchView{}, err
		}
		// Finalize canonical current revisions set-wise. Completed revisions and
		// their scores, diagnostics, and testcase history are left untouched.
		_, err = unit.Tx.ExecContext(ctx, `
UPDATE judge.revisions r SET data=jsonb_set(r.data,'{revision}',
  (r.data->'revision') || jsonb_build_object(
    'status','failed','verdict','System Error','verdictCode','system_error',
    'message',$2::text,'score',0,'totalTimeMs',0,'peakMemoryKb',0,'cases','[]'::jsonb,
    'subtaskResults','[]'::jsonb,'finishedAt',$3::text,'progress',NULL,
    'compilationFinishedAt',COALESCE(NULLIF(r.data->'revision'->'compilationFinishedAt','null'::jsonb),to_jsonb($3::text)),
    'compilationStatus',CASE WHEN NULLIF(r.data->'revision'->'compilationFinishedAt','null'::jsonb) IS NULL THEN 'failed' ELSE COALESCE(NULLIF(r.data->'revision'->>'compilationStatus',''),'failed') END
  ) - 'progress' - 'compileOutput', true), updated_at=now()
FROM judge.contest_batch_entries e
WHERE e.batch_id=$1 AND e.status IN ('queued','running')
  AND r.id=e.revision_id::text AND r.deleted_at IS NULL
  AND r.data->'revision'->>'finishedAt' IS NULL`, batchID, AdminTerminationMessage, now.Format(time.RFC3339Nano))
		if err != nil {
			return ContestBatchView{}, err
		}
		if _, err = unit.Tx.ExecContext(ctx, `UPDATE judge.contest_batch_entries SET status='failed',verdict='system_error',score=0,finished_at=$2,cursor=nextval('judge.contest_batch_log_cursor') WHERE batch_id=$1 AND status IN ('queued','running')`, batchID, now); err != nil {
			return ContestBatchView{}, err
		}
	}
	view, err := loadContestBatchView(ctx, unit.Tx, actor, contestID, batchID, 0, manage)
	if err != nil {
		return ContestBatchView{}, err
	}
	if err = unit.Tx.Commit(); err != nil {
		return ContestBatchView{}, err
	}
	return view, nil
}

func (s *Service) ContestBatch(ctx context.Context, actor, contestID, batchID uuid.UUID, after int64, manage bool) (ContestBatchView, error) {
	if s.db == nil || actor == uuid.Nil || after < 0 {
		return ContestBatchView{}, ErrInvalidSubmission
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ContestBatchView{}, err
	}
	defer tx.Rollback()
	view, err := loadContestBatchView(ctx, tx, actor, contestID, batchID, after, manage)
	if err != nil {
		return ContestBatchView{}, err
	}
	if err := tx.Commit(); err != nil {
		return ContestBatchView{}, err
	}
	return view, nil
}

type contestBatchQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadContestBatchView(ctx context.Context, db contestBatchQueryer, actor, contestID, batchID uuid.UUID, after int64, manage bool) (ContestBatchView, error) {
	return loadContestBatchViewScoped(ctx, db, actor, contestID, batchID, after, manage, false, true)
}

// loadContestBatchViewAdmin is used only after the caller has authorized the
// admin.submissions.view capability for the global batch audit surface.
func loadContestBatchViewAdmin(ctx context.Context, db contestBatchQueryer, batchID uuid.UUID, after int64, includeSubmissionIDs bool) (ContestBatchView, error) {
	return loadContestBatchViewScoped(ctx, db, uuid.Nil, uuid.Nil, batchID, after, false, true, includeSubmissionIDs)
}

func loadContestBatchViewScoped(ctx context.Context, db contestBatchQueryer, actor, contestID, batchID uuid.UUID, after int64, manage, globalScope, includeSubmissionIDs bool) (ContestBatchView, error) {
	var v ContestBatchView
	var labelsRaw, preparationRaw []byte
	var ownerID uuid.UUID
	err := db.QueryRowContext(ctx, `SELECT b.id,b.contest_id::uuid,COALESCE(NULLIF(btrim(b.name),''),COALESCE(c.data->>'name','')),b.created_at,b.status,b.total_contestants,b.total_solutions,b.total_problems,COUNT(e.id) FILTER(WHERE e.status NOT IN ('done','failed')),COUNT(DISTINCT e.contestant) FILTER(WHERE e.status NOT IN ('done','failed')),COUNT(DISTINCT e.label) FILTER(WHERE e.status NOT IN ('done','failed')),b.skipped_count,b.problem_labels,b.preparation,b.terminated_at,b.owner_id FROM judge.contest_batches b LEFT JOIN contest.contests c ON c.id=b.contest_id LEFT JOIN judge.contest_batch_entries e ON e.batch_id=b.id WHERE b.id=$1 AND ($5::boolean OR (b.contest_id=$2 AND ($4::boolean OR b.owner_id=$3))) GROUP BY b.id,b.contest_id,b.name,c.data->>'name',b.created_at,b.status,b.total_contestants,b.total_solutions,b.total_problems,b.skipped_count,b.problem_labels,b.preparation`, batchID, contestID.String(), actor, manage, globalScope).Scan(&v.ID, &v.ContestID, &v.Name, &v.CreatedAt, &v.Status, &v.TotalContestants, &v.TotalSolutions, &v.TotalProblems, &v.RemainingSolutions, &v.RemainingContestants, &v.RemainingProblems, &v.SkippedCount, &labelsRaw, &preparationRaw, &v.TerminatedAt, &ownerID)
	if err != nil {
		if err == sql.ErrNoRows {
			return ContestBatchView{}, ErrSubmissionNotFound
		}
		return ContestBatchView{}, err
	}
	v.CanTerminate = !globalScope && (manage || ownerID == actor) && (v.Status == "preparing" || v.Status == "queued" || v.Status == "running")
	if err := json.Unmarshal(labelsRaw, &v.ProblemLabels); err != nil {
		return ContestBatchView{}, err
	}
	if v.Status == "preparing" || v.Status == "failed" {
		v.Preparation = &ContestBatchPreparation{}
		if err := json.Unmarshal(preparationRaw, v.Preparation); err != nil {
			return ContestBatchView{}, err
		}
	}
	if v.ProblemLabels == nil {
		v.ProblemLabels = []string{}
	}
	if len(v.ProblemLabels) == 0 {
		var contestProblemsRaw []byte
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(c.data->'problems','[]'::jsonb) FROM contest.contests c WHERE c.id=$1`, v.ContestID.String()).Scan(&contestProblemsRaw); err == nil && len(contestProblemsRaw) > 0 {
			var cp []struct {
				Label string `json:"label"`
			}
			if json.Unmarshal(contestProblemsRaw, &cp) == nil {
				for _, item := range cp {
					if strings.TrimSpace(item.Label) != "" {
						v.ProblemLabels = append(v.ProblemLabels, strings.TrimSpace(item.Label))
					}
				}
			}
		}
	}
	labelOrder := buildLabelOrder(v.ProblemLabels)
	v.ProblemProgress = []ContestBatchProblemProgress{}
	progByFold := make(map[string]ContestBatchProblemProgress, len(v.ProblemLabels))
	var extraLabels []string
	progRows, err := db.QueryContext(ctx, `SELECT label,COUNT(*),COUNT(*) FILTER(WHERE status IN ('done','failed')),COUNT(*) FILTER(WHERE status='running') FROM judge.contest_batch_entries WHERE batch_id=$1 GROUP BY label`, batchID)
	if err != nil {
		return ContestBatchView{}, err
	}
	for progRows.Next() {
		var p ContestBatchProblemProgress
		if err := progRows.Scan(&p.Label, &p.Total, &p.Completed, &p.Running); err != nil {
			progRows.Close()
			return ContestBatchView{}, err
		}
		fold := strings.ToLower(p.Label)
		if existing, ok := progByFold[fold]; ok {
			existing.Total += p.Total
			existing.Completed += p.Completed
			existing.Running += p.Running
			progByFold[fold] = existing
		} else {
			progByFold[fold] = p
			if _, known := labelRank(labelOrder, p.Label); !known {
				extraLabels = append(extraLabels, p.Label)
			}
		}
	}
	if err := progRows.Err(); err != nil {
		progRows.Close()
		return ContestBatchView{}, err
	}
	progRows.Close()
	sort.Strings(extraLabels)
	if len(extraLabels) > 0 {
		for _, extra := range extraLabels {
			v.ProblemLabels = append(v.ProblemLabels, extra)
		}
		labelOrder = buildLabelOrder(v.ProblemLabels)
	}
	seenProg := make(map[string]bool, len(v.ProblemLabels))
	for _, label := range v.ProblemLabels {
		fold := strings.ToLower(label)
		if seenProg[fold] {
			continue
		}
		seenProg[fold] = true
		p := progByFold[fold]
		p.Label = label
		v.ProblemProgress = append(v.ProblemProgress, p)
	}

	v.ActivePrograms = []ContestBatchActiveProgram{}
	active, err := db.QueryContext(ctx, `SELECT e.contestant,e.label,CASE WHEN $2::boolean THEN e.submission_id::text END,CASE WHEN r.data->'revision'->'progress'->>'phase'='compiling' THEN 'compiling' WHEN r.data->'revision'->'progress'->>'phase'='judging' THEN 'judging' ELSE 'running' END,COALESCE((r.data->'revision'->'progress'->>'completed')::int,0),COALESCE((r.data->'revision'->'progress'->>'total')::int,0),r.updated_at FROM judge.contest_batch_entries e JOIN judge.submissions s ON s.id=e.submission_id::text AND s.deleted_at IS NULL JOIN judge.revisions r ON r.parent_id=e.submission_id::text AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL WHERE e.batch_id=$1 AND e.status='running' AND r.data->'revision'->>'status'='running' ORDER BY lower(e.contestant),e.contestant,e.label LIMIT 500`, batchID, includeSubmissionIDs)
	if err != nil {
		return ContestBatchView{}, err
	}
	for active.Next() {
		var p ContestBatchActiveProgram
		var subIDRaw sql.NullString
		var startedAt sql.NullTime
		if err := active.Scan(&p.Contestant, &p.Label, &subIDRaw, &p.Phase, &p.Completed, &p.Total, &startedAt); err != nil {
			active.Close()
			return ContestBatchView{}, err
		}
		if includeSubmissionIDs && subIDRaw.Valid {
			if parsed, parseErr := uuid.Parse(subIDRaw.String); parseErr == nil {
				p.SubmissionID = &parsed
			}
		}
		if startedAt.Valid {
			t := startedAt.Time.UTC()
			p.StartedAt = &t
		}
		v.ActivePrograms = append(v.ActivePrograms, p)
	}
	if err := active.Err(); err != nil {
		active.Close()
		return ContestBatchView{}, err
	}
	active.Close()
	sort.SliceStable(v.ActivePrograms, func(i, j int) bool {
		if v.ActivePrograms[i].Contestant != v.ActivePrograms[j].Contestant {
			li, lj := strings.ToLower(v.ActivePrograms[i].Contestant), strings.ToLower(v.ActivePrograms[j].Contestant)
			if li != lj {
				return li < lj
			}
			return v.ActivePrograms[i].Contestant < v.ActivePrograms[j].Contestant
		}
		ri, okI := labelRank(labelOrder, v.ActivePrograms[i].Label)
		rj, okJ := labelRank(labelOrder, v.ActivePrograms[j].Label)
		if okI && okJ && ri != rj {
			return ri < rj
		}
		return v.ActivePrograms[i].Label < v.ActivePrograms[j].Label
	})

	v.Entries = []ContestBatchEntryResult{}
	if !globalScope {
		entryRows, err := db.QueryContext(ctx, `SELECT e.contestant,e.label,CASE WHEN $2::boolean THEN e.submission_id::text END,
		 CASE WHEN e.status IN ('done','failed') THEN e.status WHEN r.data->'revision'->>'status'='running' THEN 'running' ELSE 'queued' END,
		 CASE WHEN e.status IN ('done','failed') THEN e.verdict WHEN r.data->'revision'->>'status'='running' THEN COALESCE(NULLIF(r.data->'revision'->'progress'->>'phase',''),'running') ELSE 'queued' END,
		 e.score,e.max_score,e.finished_at
		 FROM judge.contest_batch_entries e
		 LEFT JOIN judge.submissions s ON s.id=e.submission_id::text AND s.deleted_at IS NULL
		 LEFT JOIN judge.revisions r ON r.parent_id=s.id AND r.id=s.data->'submission'->>'currentRevisionId' AND r.deleted_at IS NULL
		 WHERE e.batch_id=$1 ORDER BY lower(e.contestant),e.contestant,e.label LIMIT 5000`, batchID, includeSubmissionIDs)
		if err != nil {
			return ContestBatchView{}, err
		}
		for entryRows.Next() {
			var entry ContestBatchEntryResult
			var subIDRaw sql.NullString
			if err := entryRows.Scan(&entry.Contestant, &entry.Label, &subIDRaw, &entry.Status, &entry.Verdict, &entry.Score, &entry.MaxScore, &entry.FinishedAt); err != nil {
				entryRows.Close()
				return ContestBatchView{}, err
			}
			if includeSubmissionIDs && subIDRaw.Valid {
				if parsed, parseErr := uuid.Parse(subIDRaw.String); parseErr == nil {
					entry.SubmissionID = &parsed
				}
			}
			v.Entries = append(v.Entries, entry)
		}
		if err := entryRows.Err(); err != nil {
			entryRows.Close()
			return ContestBatchView{}, err
		}
		entryRows.Close()
		sort.SliceStable(v.Entries, func(i, j int) bool {
			if v.Entries[i].Contestant != v.Entries[j].Contestant {
				li, lj := strings.ToLower(v.Entries[i].Contestant), strings.ToLower(v.Entries[j].Contestant)
				if li != lj {
					return li < lj
				}
				return v.Entries[i].Contestant < v.Entries[j].Contestant
			}
			ri, okI := labelRank(labelOrder, v.Entries[i].Label)
			rj, okJ := labelRank(labelOrder, v.Entries[j].Label)
			if okI && okJ && ri != rj {
				return ri < rj
			}
			return v.Entries[i].Label < v.Entries[j].Label
		})
	}
	v.Logs = []ContestBatchLog{}
	rows, err := db.QueryContext(ctx, `
		WITH result_logs AS (
			SELECT cursor, 'result'::text AS kind, ''::text AS path, ''::text AS reason,
				contestant, label, verdict, score, max_score, finished_at, submission_id::text AS submission_id
			FROM judge.contest_batch_entries
			WHERE batch_id=$1 AND status IN ('done','failed') AND cursor>$2
			ORDER BY cursor LIMIT $3
		), skipped_logs AS (
			SELECT cursor, 'skipped'::text AS kind, path, reason, ''::text AS contestant,
				''::text AS label, 'skipped'::text AS verdict, 0::float8 AS score,
				0::float8 AS max_score, finished_at, NULL::text AS submission_id
			FROM judge.contest_batch_skips
			WHERE batch_id=$1 AND cursor>$2
			ORDER BY cursor LIMIT $3
		), logs AS (
			SELECT * FROM result_logs
			UNION ALL
			SELECT * FROM skipped_logs
		)
		SELECT logs.cursor,logs.kind,logs.path,logs.reason,logs.contestant,logs.label,
			logs.verdict,logs.score,logs.max_score,logs.finished_at,s.id
		FROM logs
		LEFT JOIN judge.submissions s ON $4::boolean AND s.id=logs.submission_id AND s.deleted_at IS NULL
		ORDER BY logs.cursor LIMIT $3`, batchID, after, contestBatchLogLimit+1, includeSubmissionIDs)
	if err != nil {
		return ContestBatchView{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var log ContestBatchLog
		var submissionID sql.NullString
		if err := rows.Scan(&log.Cursor, &log.Kind, &log.Path, &log.Reason, &log.Contestant, &log.Label, &log.Verdict, &log.Score, &log.MaxScore, &log.FinishedAt, &submissionID); err != nil {
			return ContestBatchView{}, err
		}
		if includeSubmissionIDs && submissionID.Valid {
			id, err := uuid.Parse(submissionID.String)
			if err != nil {
				return ContestBatchView{}, err
			}
			log.SubmissionID = &id
		}
		v.Logs = append(v.Logs, log)
	}
	if err := rows.Err(); err != nil {
		return ContestBatchView{}, err
	}
	if len(v.Logs) > contestBatchLogLimit {
		v.HasMore = true
		v.Logs = v.Logs[:contestBatchLogLimit]
	}
	if len(v.Logs) > 0 {
		v.NextCursor = v.Logs[len(v.Logs)-1].Cursor
	} else {
		v.NextCursor = after
	}
	return v, nil
}

// ContestBatchEntriesAll reads the full per-contestant matrix for a single
// owned contest batch run inside a repeatable-read snapshot.
func (s *Service) ReserveContestBatch(ctx context.Context, actor, contestID, inputID uuid.UUID, contentType string, size int64, configRevision int) (ContestBatchView, error) {
	if s.db == nil || actor == uuid.Nil || contestID == uuid.Nil || inputID == uuid.Nil || size <= 0 || configRevision < 0 {
		return ContestBatchView{}, ErrInvalidSubmission
	}
	contentType = strings.TrimSpace(contentType)
	if contentType == "" {
		return ContestBatchView{}, ErrInvalidSubmission
	}
	unit, err := store.BeginUnit(s.db, ctx, true, actor, "contest_batch_reserve", "")
	if err != nil {
		return ContestBatchView{}, err
	}
	defer unit.Tx.Rollback()
	var own, all int
	if err := unit.Tx.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE owner_id=$1),count(*) FROM judge.contest_batches WHERE status='preparing'`, actor).Scan(&own, &all); err != nil {
		return ContestBatchView{}, err
	}
	if own >= contestBatchQueuedPerOwner || all >= contestBatchQueuedGlobal {
		return ContestBatchView{}, ErrContestBatchQueueFull
	}
	id, now := uuid.New(), time.Now().UTC()
	prep := ContestBatchPreparation{Phase: "waiting", Total: 0, FileCount: 0, TotalBytes: size}
	raw, _ := json.Marshal(prep)
	if _, err := unit.Tx.ExecContext(ctx, `INSERT INTO judge.contest_batches(id,contest_id,owner_id,created_at,status,total_solutions,total_contestants,total_problems,skipped_count,problem_labels,preparation) VALUES($1,$2,$3,$4,'preparing',0,0,0,0,'[]'::jsonb,$5::jsonb)`, id, contestID.String(), actor, now, string(raw)); err != nil {
		return ContestBatchView{}, err
	}
	if _, err := unit.Tx.ExecContext(ctx, `INSERT INTO judge.contest_batch_uploads(batch_id,input_id,content_type,size,config_revision) VALUES($1,$2,$3,$4,$5)`, id, inputID, contentType, size, configRevision); err != nil {
		return ContestBatchView{}, err
	}
	var contestName string
	if err := unit.Tx.QueryRowContext(ctx, `SELECT COALESCE(data->>'name','') FROM contest.contests WHERE id=$1 AND deleted_at IS NULL`, contestID.String()).Scan(&contestName); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ContestBatchView{}, err
	}
	if err := unit.Tx.Commit(); err != nil {
		return ContestBatchView{}, err
	}
	return ContestBatchView{ID: id, ContestID: contestID, Name: contestName, CreatedAt: now, Status: "preparing", Preparation: &prep, Logs: []ContestBatchLog{}, ProblemLabels: []string{}, ProblemProgress: []ContestBatchProblemProgress{}, ActivePrograms: []ContestBatchActiveProgram{}, Entries: []ContestBatchEntryResult{}}, nil
}

// CheckContestBatchIntake rejects a body before the API reads or stages it
// when the durable preparation backlog is already full. Reserve repeats this
// check under the serialized write lock to close the admission race.
func (s *Service) CheckContestBatchIntake(ctx context.Context, actor uuid.UUID) error {
	if s.db == nil || actor == uuid.Nil {
		return ErrInvalidSubmission
	}
	var own, all int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE owner_id=$1),count(*) FROM judge.contest_batches WHERE status='preparing'`, actor).Scan(&own, &all); err != nil {
		return err
	}
	if own >= contestBatchQueuedPerOwner || all >= contestBatchQueuedGlobal {
		return ErrContestBatchQueueFull
	}
	return nil
}

func (s *Service) ClaimContestBatchPreparation(ctx context.Context) (*ContestBatchUpload, error) {
	if s.db == nil {
		return nil, ErrJudgeUnavailable
	}
	unit, err := store.BeginUnit(s.db, ctx, true, uuid.Nil, "contest_batch_claim", "")
	if err != nil {
		return nil, err
	}
	defer unit.Tx.Rollback()
	var out ContestBatchUpload
	out.LeaseID = uuid.New()
	err = unit.Tx.QueryRowContext(ctx, `SELECT b.id,b.owner_id,b.contest_id::uuid,u.input_id,u.content_type,u.size,u.config_revision FROM judge.contest_batches b JOIN judge.contest_batch_uploads u ON u.batch_id=b.id WHERE b.status='preparing' AND (u.lease_id IS NULL OR u.lease_expires_at<=now()) AND (SELECT count(*) FROM judge.contest_batches x LEFT JOIN judge.contest_batch_uploads xu ON xu.batch_id=x.id WHERE x.owner_id=b.owner_id AND (x.status IN ('queued','running') OR (x.status='preparing' AND xu.lease_expires_at>now()))) < $1 AND (SELECT count(*) FROM judge.contest_batches x LEFT JOIN judge.contest_batch_uploads xu ON xu.batch_id=x.id WHERE x.status IN ('queued','running') OR (x.status='preparing' AND xu.lease_expires_at>now())) < $2 ORDER BY b.created_at,b.id LIMIT 1 FOR UPDATE OF b SKIP LOCKED`, contestBatchActivePerOwner, contestBatchActiveGlobal).Scan(&out.ID, &out.OwnerID, &out.ContestID, &out.InputID, &out.ContentType, &out.Size, &out.ConfigRevision)
	if err == sql.ErrNoRows {
		if e := unit.Tx.Commit(); e != nil {
			return nil, e
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := unit.Tx.ExecContext(ctx, `UPDATE judge.contest_batch_uploads SET lease_id=$2,lease_expires_at=now()+interval '45 seconds' WHERE batch_id=$1`, out.ID, out.LeaseID); err != nil {
		return nil, err
	}
	if err := unit.Tx.Commit(); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *Service) UpdateContestBatchPreparation(ctx context.Context, upload ContestBatchUpload, progress ContestBatchPreparation) error {
	if s.db == nil || upload.ID == uuid.Nil || upload.LeaseID == uuid.Nil {
		return ErrInvalidSubmission
	}
	unit, err := store.BeginUnit(s.db, ctx, true, upload.OwnerID, "contest_batch_progress", "")
	if err != nil {
		return err
	}
	defer unit.Tx.Rollback()
	var result sql.Result
	if progress.Phase == "" {
		result, err = unit.Tx.ExecContext(ctx, `UPDATE judge.contest_batch_uploads SET lease_expires_at=now()+interval '45 seconds' FROM judge.contest_batches b WHERE batch_id=$1 AND lease_id=$2 AND lease_expires_at>now() AND b.id=batch_id AND b.status='preparing'`, upload.ID, upload.LeaseID)
	} else {
		raw, e := json.Marshal(progress)
		if e != nil {
			return e
		}
		result, err = unit.Tx.ExecContext(ctx, `UPDATE judge.contest_batch_uploads u SET lease_expires_at=now()+interval '45 seconds' FROM judge.contest_batches b WHERE u.batch_id=$1 AND u.lease_id=$2 AND u.lease_expires_at>now() AND b.id=u.batch_id AND b.status='preparing'`, upload.ID, upload.LeaseID)
		if err == nil {
			result, err = unit.Tx.ExecContext(ctx, `UPDATE judge.contest_batches b SET preparation=$3::jsonb FROM judge.contest_batch_uploads u WHERE b.id=$1 AND u.batch_id=b.id AND u.lease_id=$2 AND u.lease_expires_at>now() AND b.status='preparing'`, upload.ID, upload.LeaseID, string(raw))
		}
	}
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrContestBatchConflict
	}
	return unit.Tx.Commit()
}

func (s *Service) FailContestBatchPreparation(ctx context.Context, upload ContestBatchUpload, failure ContestBatchPreparationError) error {
	if failure.Code == "" {
		failure.Code = "preparation_failed"
	}
	if failure.Message == "" {
		failure.Message = "Batch preparation failed"
	}
	unit, err := store.BeginUnit(s.db, ctx, true, upload.OwnerID, "contest_batch_fail", "")
	if err != nil {
		return err
	}
	defer unit.Tx.Rollback()
	var prep ContestBatchPreparation
	if err = unit.Tx.QueryRowContext(ctx, `SELECT preparation FROM judge.contest_batches b JOIN judge.contest_batch_uploads u ON u.batch_id=b.id WHERE b.id=$1 AND b.status='preparing' AND u.lease_id=$2 AND u.lease_expires_at>now() FOR UPDATE OF b`, upload.ID, upload.LeaseID).Scan((*jsonScanner)(&prep)); err != nil {
		return ErrContestBatchConflict
	}
	prep.Error = &failure
	raw, _ := json.Marshal(prep)
	if _, err = unit.Tx.ExecContext(ctx, `UPDATE judge.contest_batches SET status='failed',preparation=$2::jsonb WHERE id=$1`, upload.ID, string(raw)); err != nil {
		return err
	}
	if err = unit.Tx.Commit(); err != nil {
		return err
	}
	return nil
}

type jsonScanner ContestBatchPreparation

func (j *jsonScanner) Scan(src any) error {
	b, ok := src.([]byte)
	if !ok {
		return ErrInvalidSubmission
	}
	return json.Unmarshal(b, (*ContestBatchPreparation)(j))
}

func (s *Service) FinalizeContestBatch(ctx context.Context, upload ContestBatchUpload, sources []ContestBatchSource, skipped []ContestBatchSkip, problemLabels []string, revalidate func() error) (ContestBatchView, error) {
	if upload.ID == uuid.Nil || upload.LeaseID == uuid.Nil {
		return ContestBatchView{}, ErrInvalidSubmission
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	heartErr := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-workCtx.Done():
				return
			case <-ticker.C:
				if err := s.UpdateContestBatchPreparation(workCtx, upload, ContestBatchPreparation{}); err != nil {
					select {
					case heartErr <- err:
					default:
					}
					cancel()
					return
				}
			}
		}
	}()
	view, err := s.createContestBatch(workCtx, upload.OwnerID, upload.ContestID, upload.ID, &upload, sources, skipped, problemLabels, revalidate)
	cancel()
	<-done
	if err != nil {
		return ContestBatchView{}, err
	}
	select {
	case err := <-heartErr:
		return ContestBatchView{}, err
	default:
	}
	return view, nil
}

func (s *Service) ContestBatchEntriesAll(ctx context.Context, actor, contestID, batchID uuid.UUID, manage bool) (ContestBatchView, []ContestBatchEntryResult, error) {
	if s.db == nil || actor == uuid.Nil || contestID == uuid.Nil || batchID == uuid.Nil {
		return ContestBatchView{}, nil, ErrInvalidSubmission
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ContestBatchView{}, nil, err
	}
	defer tx.Rollback()
	view, err := loadContestBatchView(ctx, tx, actor, contestID, batchID, 0, manage)
	if err != nil {
		return ContestBatchView{}, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT contestant,label,status,verdict,score,max_score,finished_at FROM judge.contest_batch_entries WHERE batch_id=$1 ORDER BY lower(contestant),contestant,label`, batchID)
	if err != nil {
		return ContestBatchView{}, nil, err
	}
	defer rows.Close()
	out := []ContestBatchEntryResult{}
	for rows.Next() {
		var entry ContestBatchEntryResult
		if err := rows.Scan(&entry.Contestant, &entry.Label, &entry.Status, &entry.Verdict, &entry.Score, &entry.MaxScore, &entry.FinishedAt); err != nil {
			return ContestBatchView{}, nil, err
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return ContestBatchView{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return ContestBatchView{}, nil, err
	}
	return view, out, nil
}

// syncBatchSubmissionResult projects the already aggregated canonical result
// into the batch summary in the same transaction as ApplyResult. The guarded
// update assigns one cursor only, so retries cannot append duplicate log rows.
func syncBatchSubmissionResult(tx *sql.Tx, stored *StoredSubmission) error {
	if stored == nil || stored.BatchID == uuid.Nil {
		return nil
	}
	revision := stored.currentRevision()
	if revision.FinishedAt == nil {
		return nil
	}
	var lockedBatch uuid.UUID
	if err := tx.QueryRow(`SELECT id FROM judge.contest_batches WHERE id=$1 FOR UPDATE`, stored.BatchID).Scan(&lockedBatch); err != nil {
		return err
	}
	status, verdict := "done", revision.Verdict
	if revision.Status == SubmissionStatusFailed || VerdictCode(revision.Verdict) == "system_error" {
		status = "failed"
	}
	result, err := tx.Exec(`UPDATE judge.contest_batch_entries e SET status=$3,verdict=$4,score=$5,finished_at=$6,cursor=nextval('judge.contest_batch_log_cursor') FROM judge.contest_batches b WHERE e.submission_id=$1 AND e.batch_id=$2 AND e.status IN ('queued','running') AND b.id=e.batch_id AND b.status IN ('queued','running')`, stored.ID, stored.BatchID, status, VerdictCode(verdict), revision.Score, revision.FinishedAt.UTC())
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return nil
	}
	_, err = tx.Exec(`UPDATE judge.contest_batches b SET status=CASE WHEN EXISTS(SELECT 1 FROM judge.contest_batch_entries e WHERE e.batch_id=b.id AND e.status IN ('queued','running')) THEN 'running' ELSE 'done' END WHERE b.id=$1 AND b.status IN ('queued','running')`, stored.BatchID)
	return err
}
