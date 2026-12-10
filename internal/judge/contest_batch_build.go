package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"hsoj/internal/problem"
	"hsoj/internal/store"
)

// A template lives only for this preparation. All solutions for the label use
// the same published revisions, language, test files, tools and scoring rules.
type batchJobTemplate struct {
	detail     problem.ProblemDetail
	job        Job
	score      *scoreSnapshot
	caseIDs    []string
	batchScore *contestBatchScoreSnapshot
	language   string
	testdataID uuid.UUID
}

type preparedBatchSolution struct {
	template *batchJobTemplate
	stored   *StoredSubmission
	main     File
}

func (s *Service) prepareBatchTemplate(ctx context.Context, actor, batchID uuid.UUID, source ContestBatchSource, now time.Time) (preparedBatchSolution, error) {
	detail, ready := problem.PublishedDetail(source.Problem)
	if !ready || detail.CurrentRevision.TypeCode == "output_only" {
		return preparedBatchSolution{}, ErrContestBatchUnsupported
	}
	config, err := problem.ParseJudgeConfig(detail.CurrentRevision.TypeConfig)
	if err != nil || problem.ValidateJudgeConfig(detail.CurrentRevision.TypeCode, config) != nil {
		return preparedBatchSolution{}, ErrJudgeConfigInvalid
	}
	if config.Communication != nil && config.Communication.Mode == "dual_source" {
		return preparedBatchSolution{}, ErrContestBatchUnsupported
	}
	if source.Testdata.PublishedAt == nil || countCases(source.Testdata) == 0 {
		return preparedBatchSolution{}, ErrTestdataUnpublished
	}
	language := newestEnabledCPP(detail.Languages)
	if language == "" {
		return preparedBatchSolution{}, ErrUnsupportedLanguage
	}
	input := SubmissionInput{Actor: actor, ProblemSlug: detail.Slug, Language: language, SourceText: source.Code}
	stored, job, err := s.prepareSubmission(ctx, input, detail, source.Testdata, nil, batchID, false, false, now)
	if err != nil {
		return preparedBatchSolution{}, err
	}
	// buildJob materializes the main source first for every supported batch mode.
	if len(job.Sources) != 1 || len(job.Files) == 0 || job.Files[0].ID != job.Sources[0].FileID {
		return preparedBatchSolution{}, ErrContestBatchUnsupported
	}
	r := stored.currentRevision()
	template := &batchJobTemplate{detail: detail, job: job, score: r.scoreMeta, caseIDs: r.ExpectedCaseIDs, batchScore: batchScoreSnapshot(r.scoreMeta), language: language, testdataID: source.Testdata.ID}
	return preparedBatchSolution{template: template, stored: stored, main: job.Files[0]}, nil
}

func (s *Service) prepareBatchSolutions(ctx context.Context, actor, batchID uuid.UUID, upload *ContestBatchUpload, sources []ContestBatchSource, now time.Time) ([]preparedBatchSolution, []contestBatchEntry, error) {
	prepared := make([]preparedBatchSolution, len(sources))
	entries := make([]contestBatchEntry, len(sources))
	if len(sources) == 0 {
		return prepared, entries, nil
	}
	objects, _, err := s.objectPipeline()
	if err != nil {
		return nil, nil, err
	}
	report := func(completed int) error {
		if upload == nil {
			return nil
		}
		return s.UpdateContestBatchPreparation(ctx, *upload, ContestBatchPreparation{Phase: "building", Completed: completed, Total: len(sources), FileIndex: completed, FileCount: len(sources)})
	}
	if err := report(0); err != nil {
		return nil, nil, err
	}
	lastReport := time.Now()
	templates := make(map[string]*batchJobTemplate)
	const chunkSize = 64
	for start := 0; start < len(sources); start += chunkSize {
		end := min(start+chunkSize, len(sources))
		group, workCtx := errgroup.WithContext(ctx)
		group.SetLimit(8)
		for i := start; i < end; i++ {
			src := sources[i]
			label, contestant := strings.TrimSpace(src.Label), strings.TrimSpace(src.Contestant)
			if label == "" || contestant == "" {
				err = ErrInvalidSubmission
				break
			}
			template := templates[label]
			if template == nil {
				first, e := s.prepareBatchTemplate(workCtx, actor, batchID, src, now)
				if e != nil {
					err = e
					break
				}
				templates[label] = first.template
				prepared[i] = first
				continue
			}
			if template.detail.ID != src.Problem.ID || template.detail.PublishedRevisionID != src.Problem.PublishedRevisionID || template.testdataID != src.Testdata.ID {
				err = ErrContestBatchConflict
				break
			}
			group.Go(func() error {
				input := SubmissionInput{Actor: actor, ProblemSlug: template.detail.Slug, Language: template.language, SourceText: src.Code}
				stored := newSubmissionRecord(input, template.detail, src.Testdata, nil, batchID, false, false, now)
				stored.CodeBytes = int64(len(src.Code))
				revision := &stored.revisions[0]
				revision.RunID = uuid.NewString()
				revision.ExpectedCaseIDs = template.caseIDs
				revision.scoreMeta = template.score
				revision.VerdictCode = VerdictCode(revision.Verdict)
				m := newMaterializer(objects, actor, template.detail.Slug)
				if _, err := m.text(workCtx, src.Code, "source", "text/plain; charset=utf-8"); err != nil {
					return err
				}
				prepared[i] = preparedBatchSolution{template: template, stored: stored, main: m.entries[0]}
				return nil
			})
		}
		groupErr := group.Wait()
		if err != nil {
			return nil, nil, err
		}
		if groupErr != nil {
			return nil, nil, groupErr
		}
		if end == len(sources) || time.Since(lastReport) >= 500*time.Millisecond {
			if err := report(end); err != nil {
				return nil, nil, err
			}
			lastReport = time.Now()
		}
	}
	for i, sol := range prepared {
		src := sources[i]
		sol.stored.BatchContestant = strings.TrimSpace(src.Contestant)
		r := sol.stored.currentRevision()
		entries[i] = contestBatchEntry{ID: uuid.New(), BatchID: batchID, SubmissionID: sol.stored.ID, Contestant: sol.stored.BatchContestant, Label: strings.TrimSpace(src.Label), JobID: r.JobID, RevisionID: r.ProblemRevisionID, TestdataRevisionID: r.TestdataRevisionID, ExpectedCaseIDs: r.ExpectedCaseIDs, ScoreSnapshot: sol.template.batchScore, Status: "queued", MaxScore: sol.template.batchScore.TotalMax}
	}
	return prepared, entries, nil
}

// Only the current chunk needs a full wire file table. Other solutions retain
// a reference to the template and their own main source until the transaction.
func (sol preparedBatchSolution) job() Job {
	job := sol.template.job
	revision := sol.stored.currentRevision()
	job.JobID, job.SubmissionID, job.RunID = revision.JobID.String(), sol.stored.ID.String(), revision.RunID
	job.Sources = []Source{job.Sources[0]}
	job.Sources[0].FileID = sol.main.ID
	job.Files = append([]File(nil), job.Files...)
	job.Files[0] = sol.main
	return job
}

func insertBatchSolutions(ctx context.Context, tx *sql.Tx, batchID uuid.UUID, solutions []preparedBatchSolution, entries []contestBatchEntry) error {
	for start := 0; start < len(solutions); {
		// Within a label the two JSON snapshots are identical. Pass them once
		// per statement even for problems with thousands of test points.
		end := start + 1
		for end < len(solutions) && end-start < 64 && solutions[end].template == solutions[start].template {
			end++
		}
		ids, jobIDs, submissionIDs, names := []string{}, []string{}, []string{}, []string{}
		canonical := NewService(nil, nil)
		for i := start; i < end; i++ {
			e, sol := entries[i], solutions[i]
			ids = append(ids, e.ID.String())
			jobIDs = append(jobIDs, e.JobID.String())
			submissionIDs = append(submissionIDs, e.SubmissionID.String())
			names = append(names, e.Contestant)
			canonical.items[sol.stored.ID] = sol.stored
			canonical.pendingJobs = append(canonical.pendingJobs, queuedJob{Job: sol.job(), BatchID: batchID.String()})
		}
		e := entries[start]
		caseIDs, err := json.Marshal(e.ExpectedCaseIDs)
		if err != nil {
			return err
		}
		score, err := json.Marshal(e.ScoreSnapshot)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO judge.contest_batch_entries
		(id,batch_id,contestant,label,job_id,revision_id,testdata_revision_id,expected_case_ids,score_snapshot,status,max_score,submission_id)
		SELECT id::uuid,$1,contestant,$2,job::uuid,$3,$4,$5::jsonb,$6::jsonb,'queued',$7,submission::uuid
		FROM unnest($8::text[],$9::text[],$10::text[],$11::text[]) v(id,job,submission,contestant)`, batchID, e.Label, e.RevisionID, e.TestdataRevisionID, caseIDs, score, e.MaxScore, ids, jobIDs, submissionIDs, names)
		if err != nil {
			return err
		}
		if err := store.InsertNewRows(ctx, tx, canonical.databaseRows()); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func insertBatchSkips(ctx context.Context, tx *sql.Tx, batchID uuid.UUID, now time.Time, skips []ContestBatchSkip) error {
	for start := 0; start < len(skips); start += 512 {
		chunk := skips[start:min(start+512, len(skips))]
		paths, reasons := make([]string, len(chunk)), make([]string, len(chunk))
		for i, s := range chunk {
			paths[i], reasons[i] = s.Path, s.Reason
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO judge.contest_batch_skips(batch_id,path,reason,finished_at,cursor)
		SELECT $1,path,reason,$2,nextval('judge.contest_batch_log_cursor') FROM unnest($3::text[],$4::text[]) WITH ORDINALITY v(path,reason,ord) ORDER BY ord`, batchID, now, paths, reasons)
		if err != nil {
			return err
		}
	}
	return nil
}
