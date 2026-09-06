package judge

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type Worker struct {
	Stream, ResultStream, Group, Consumer string
	ReclaimAfter                          time.Duration
	seen                                  sync.Map
}

func New(stream, resultStream, group, consumer string) *Worker {
	return &Worker{Stream: stream, ResultStream: resultStream, Group: group, Consumer: consumer, ReclaimAfter: 2 * time.Minute}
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
		return fmt.Errorf("message %s: %w", message.ID, err)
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
	envelope, err := EncodeEnvelope("judge.job_result", result)
	if err != nil {
		w.seen.Delete(key)
		return err
	}
	if _, err = client.XAdd(ctx, &redis.XAddArgs{Stream: w.ResultStream, Values: map[string]any{
		"schema_version": SchemaVersion, "message_type": "judge.job_result", "payload": envelope,
	}}).Result(); err != nil {
		w.seen.Delete(key)
		return err
	}
	return nil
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
	result := JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: job.Attempt, Verdict: "system_error", CaseCount: len(job.TestCases), Compiler: job.Compiler, Isolate: job.Isolate}
	// The execution adapter is intentionally isolated here: every future compile/run
	// command must be invoked through isolate and never receive user shell commands.
	for i, tc := range job.TestCases {
		select {
		case <-ctx.Done():
			return JobResult{}, ctx.Err()
		default:
		}
		result.CaseResults = append(result.CaseResults, CaseResult{
			JobID: job.JobID, RunID: job.RunID, CaseID: tc.UUID, CaseNo: tc.CaseNo, CPUId: i % job.Policy.MaxParallelCases,
			Status: "system_error", Verdict: "SystemError", Sandbox: "isolate-pending",
		})
	}
	return result, nil
}

func Isolate(ctx context.Context, args ...string) error {
	return exec.CommandContext(ctx, "isolate", args...).Run()
}
