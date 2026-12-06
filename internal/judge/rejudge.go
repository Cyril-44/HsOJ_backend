package judge

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

// Rejudges use the latest published configuration and data. Each new run pins
// its own scoring snapshot; previous runs retain their original results.
func (s *Service) rejudgeInputs(actor uuid.UUID, slug string) (problem.ProblemDetail, problem.TestDataRevision, error) {
	detail, data, err := s.problems.PublishedInputs(actor, slug)
	if err != nil {
		return detail, problem.TestDataRevision{}, err
	}
	detail, ready := problem.PublishedDetail(detail)
	if !ready {
		return detail, problem.TestDataRevision{}, ErrTestdataUnpublished
	}
	if data.PublishedAt == nil || countCases(data) == 0 {
		return detail, data, ErrTestdataUnpublished
	}
	return detail, data, nil
}

func (s *Service) prepareRejudge(ctx context.Context, actor uuid.UUID, stored *StoredSubmission, reason string, objects ObjectStore, storage StorageEndpoint, detail problem.ProblemDetail, data problem.TestDataRevision) (SubmissionRevision, Job, error) {
	old := stored.currentRevision()
	revision := SubmissionRevision{
		ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Trigger: "rejudge", JobID: uuid.New(),
		ProblemRevisionID: detail.CurrentRevision.ID, TestdataRevisionID: data.ID,
		SourceSHA256: old.SourceSHA256, IsOpenSource: stored.Sharing.IsOpenSource,
		RequestedBy: actor, Reason: strings.TrimSpace(reason),
		Status: SubmissionStatusQueued, Verdict: "queued", VerdictCode: "pending", CreatedAt: time.Now().UTC(),
	}
	// Keep the submission's original language even if it is no longer enabled
	// for new submissions; apply its latest published compiler options.
	_, options := resolveLanguageOptions(detail.Languages, stored.Language)
	job, err := buildJob(ctx, objects, storage, stored, detail.CurrentRevision, data, revision, stored.source, stored.partnerSource, options)
	if err != nil {
		return SubmissionRevision{}, Job{}, err
	}
	revision.RunID = job.RunID
	revision.ExpectedCaseIDs = testCaseIDs(job.Tests)
	revision.scoreMeta = problemScoreSnapshot(detail.CurrentRevision, data)
	return revision, job, nil
}

func (s *Service) appendRejudge(stored *StoredSubmission, revision SubmissionRevision) {
	stored.revisions = append(stored.revisions, revision)
	stored.CurrentRevisionID = revision.ID
	stored.UpdatedAt = revision.CreatedAt
	stored.jobs[revision.JobID] = stored.ID
	s.byJob[revision.JobID] = stored.ID
}

// RejudgeProblem queues every submission (including contests and teams) in one
// transaction. Jobs become dispatchable only after all revisions have committed.
func (s *Service) RejudgeProblem(ctx context.Context, actor uuid.UUID, slug, reason string) (int, error) {
	if s.problems == nil || !s.problems.Can(actor, slug, problem.PermissionManage) {
		return 0, ErrSubmissionForbidden
	}
	if !validRevisionReason(reason) {
		return 0, ErrInvalidSubmission
	}
	if s.db != nil {
		count := 0
		var jobs []queuedJob
		err := s.runDatabase("", actor, true, "RejudgeProblem", reason, func(rows *Service) error {
			var err error
			count, err = rows.RejudgeProblem(ctx, actor, slug, reason)
			jobs = rows.pendingJobs
			return err
		})
		if err != nil {
			return 0, err
		}
		for _, job := range jobs {
			s.publish(uuid.MustParse(job.Job.SubmissionID), LiveEvent{Type: "submission.rejudge_queued"})
		}
		return count, nil
	}
	detail, data, err := s.rejudgeInputs(actor, slug)
	if err != nil {
		return 0, err
	}
	objects, storage, err := s.objectPipeline()
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	var queued []uuid.UUID
	defer func() {
		s.mu.Unlock()
		for _, id := range queued {
			s.publish(id, LiveEvent{Type: "submission.rejudge_queued"})
		}
	}()
	items := []*StoredSubmission{}
	for _, stored := range s.items {
		if stored.ProblemID == detail.ID && stored.BatchID == uuid.Nil {
			if stored.ContestID != uuid.Nil && !s.identities.IsAdmin(actor) {
				manage, _, _, _, _ := s.submissionContestAccess(actor, stored.ContestID, stored.VirtualParticipationID)
				if !manage {
					continue
				}
			}
			items = append(items, stored)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID.String() < items[j].ID.String() })
	revisions := make([]SubmissionRevision, len(items))
	jobs := make([]Job, len(items))
	for i, stored := range items {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		revisions[i], jobs[i], err = s.prepareRejudge(ctx, actor, stored, reason, objects, storage, detail, data)
		if err != nil {
			return 0, err
		}
	}
	for i, stored := range items {
		s.appendRejudge(stored, revisions[i])
		s.pendingJobs = append(s.pendingJobs, queuedJob{Job: jobs[i]})
		queued = append(queued, stored.ID)
	}
	return len(items), nil
}
