package judge

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"time"

	"github.com/redis/go-redis/v9"
)

type Worker struct{ Stream, Group, Consumer string }

func New(stream, group, consumer string) *Worker {
	return &Worker{Stream: stream, Group: group, Consumer: consumer}
}
func (w *Worker) Run(ctx context.Context, client *redis.Client) error {
	for {
		streams, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: w.Group, Consumer: w.Consumer, Streams: []string{w.Stream, ">"}, Count: 1, Block: time.Second,
		}).Result()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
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
func (w *Worker) processMessage(ctx context.Context, client *redis.Client, message redis.XMessage) error {
	jobID, ok := message.Values["jobId"].(string)
	if !ok || jobID == "" {
		return fmt.Errorf("judge message %s has no jobId", message.ID)
	}
	return w.Process(ctx, jobID)
}
func Isolate(ctx context.Context, args ...string) error {
	c := exec.CommandContext(ctx, "isolate", args...)
	c.Stdout = nil
	c.Stderr = nil
	return c.Run()
}
func (w *Worker) Process(ctx context.Context, jobID string) error {
	slog.Info("processing judge job", "jobId", jobID)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(1 * time.Millisecond):
		return nil
	}
}
