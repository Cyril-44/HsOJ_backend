package judge

import (
	"context"
	"log/slog"
	"os/exec"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type Worker struct {
	Stream, ResultStream, Group, Consumer string
	// DeadStream receives malformed messages (reason + raw payload) so the
	// jobs stream can still be ACKed without losing the evidence.
	DeadStream   string
	ReclaimAfter time.Duration
	seen         sync.Map
}

func New(stream, resultStream, group, consumer string) *Worker {
	return &Worker{Stream: stream, ResultStream: resultStream, Group: group, Consumer: consumer, DeadStream: DefaultDeadStream, ReclaimAfter: 2 * time.Minute}
}

func (w *Worker) Run(ctx context.Context, client *redis.Client) error {
	if err := ensureGroup(ctx, client, w.Stream, w.Group); err != nil {
		return err
	}
	for {
		reclaimed, err := w.reclaim(ctx, client)
		if err != nil {
			slog.Warn("judge pending reclaim failed", "error", err)
		}
		for _, message := range reclaimed {
			if err := w.processMessage(ctx, client, message); err == nil {
				if err := client.XAck(ctx, w.Stream, w.Group, message.ID).Err(); err != nil {
					return err
				}
			} else {
				slog.Error("reclaimed judge job failed", "messageId", message.ID, "error", err)
			}
		}
		streams, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: w.Group, Consumer: w.Consumer, Streams: []string{w.Stream, ">"}, Count: 1, Block: time.Second,
		}).Result()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == redis.Nil {
				continue
			}
			return err
		}
		for _, stream := range streams {
			for _, message := range stream.Messages {
				if err := w.processMessage(ctx, client, message); err != nil {
					slog.Error("judge job failed", "messageId", message.ID, "error", err)
					continue
				}
				if err := client.XAck(ctx, w.Stream, w.Group, message.ID).Err(); err != nil {
					return err
				}
			}
		}
	}
}

func ensureGroup(ctx context.Context, client *redis.Client, stream, group string) error {
	err := client.XGroupCreateMkStream(ctx, stream, group, "0").Err()
	if err != nil && err.Error() != "BUSYGROUP Consumer Group name already exists" {
		return err
	}
	return nil
}

func (w *Worker) reclaim(ctx context.Context, client *redis.Client) ([]redis.XMessage, error) {
	messages, _, err := client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream: w.Stream, Group: w.Group, Consumer: w.Consumer, MinIdle: w.ReclaimAfter, Start: "0-0", Count: 1,
	}).Result()
	return messages, err
}

func (w *Worker) processMessage(ctx context.Context, client *redis.Client, message redis.XMessage) error {
	job, err := DecodeJob(message.Values)
	if err != nil {
		// Malformed jobs go to the dead-letter stream (payload kept verbatim)
		// and are ACKed so the queue keeps draining.
		w.deadLetter(ctx, client, message, err)
		return nil
	}
	key := job.IdempotencyKey()
	if _, loaded := w.seen.LoadOrStore(key, struct{}{}); loaded {
		return nil
	}
	result, err := w.Process(ctx, job)
	if err != nil {
		w.seen.Delete(key)
		return err
	}
	if _, err = PublishResult(ctx, client, w.ResultStream, result); err != nil {
		w.seen.Delete(key)
		return err
	}
	return nil
}

func (w *Worker) deadLetter(ctx context.Context, client *redis.Client, message redis.XMessage, reason error) {
	if w.DeadStream == "" || client == nil {
		return
	}
	payload, _ := message.Values["payload"].(string)
	values := map[string]any{
		"source_stream": w.Stream, "message_id": message.ID,
		"reason": reason.Error(), "payload": payload,
	}
	if _, err := client.XAdd(ctx, &redis.XAddArgs{Stream: w.DeadStream, Values: values}).Result(); err != nil {
		slog.Error("judge dead-letter write failed", "messageId", message.ID, "error", err)
	}
	slog.Warn("judge job dead-lettered", "messageId", message.ID, "reason", reason)
}

func (w *Worker) Process(ctx context.Context, job Job) (JobResult, error) {
	if err := job.Validate(); err != nil {
		return JobResult{}, err
	}
	slog.Info("processing judge job", "jobId", job.JobID, "attempt", job.Attempt)
	select {
	case <-ctx.Done():
		return JobResult{}, ctx.Err()
	default:
	}
	result := JobResult{
		JobID: job.JobID, SubmissionID: job.SubmissionID, RevisionNo: job.RevisionNo,
		RunID: job.RunID, Attempt: job.Attempt, Verdict: "system_error", CaseCount: len(job.Tests),
	}
	// The execution adapter is intentionally isolated here: every future compile/run
	// command must be invoked through isolate and never receive user shell commands.
	for i, test := range job.Tests {
		select {
		case <-ctx.Done():
			return JobResult{}, ctx.Err()
		default:
		}
		result.CaseResults = append(result.CaseResults, CaseResult{
			JobID: job.JobID, RunID: job.RunID, CaseID: test.CaseID, CaseNo: i + 1, CPUId: i,
			Verdict: "system_error", Sandbox: "isolate-pending",
		})
	}
	return result, nil
}

func Isolate(ctx context.Context, args ...string) error {
	return exec.CommandContext(ctx, "isolate", args...).Run()
}
