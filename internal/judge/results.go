package judge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultDeadStream is the shared dead-letter stream for malformed judge
// messages (jobs and results alike); raw payloads are preserved for triage.
const DefaultDeadStream = "oj:judge:dead"

type ResultHandler func(context.Context, JobResult) error
type ProgressHandler func(context.Context, string, JobProgress) error

func ensureGroup(ctx context.Context, client *redis.Client, stream, group string) error {
	err := client.XGroupCreateMkStream(ctx, stream, group, "0").Err()
	if err != nil && err.Error() != "BUSYGROUP Consumer Group name already exists" {
		return err
	}
	return nil
}

type deadLetterWriter func(ctx context.Context, reason error, payload string) error

func redisDeadLetter(client *redis.Client, sourceStream string) deadLetterWriter {
	return func(ctx context.Context, reason error, payload string) error {
		values := map[string]any{
			"source_stream": sourceStream, "reason": reason.Error(), "payload": payload,
		}
		if _, err := client.XAdd(ctx, &redis.XAddArgs{Stream: DefaultDeadStream, Values: values}).Result(); err != nil {
			slog.Error("judge dead-letter write failed", "error", err)
			return err
		}
		return nil
	}
}

// ConsumeResults ACKs only after the API has durably handled a result
// message.  Persistence and authorization remain API responsibilities; this
// package only owns the Redis delivery contract. Payload is the JobResult
// object itself (terminal schema v4; no nested envelope). Progress messages share
// the stream and commit before ACK. A malformed message is
// dead-lettered and skipped so one bad message can never stop the consumer;
// only a handler (persistence) failure stops the loop for operator action.
func ConsumeResults(ctx context.Context, client *redis.Client, stream, group, consumer string, handler ResultHandler, progress ProgressHandler) error {
	if client == nil || handler == nil {
		return fmt.Errorf("redis client and result handler are required")
	}
	if err := ensureGroup(ctx, client, stream, group); err != nil {
		return err
	}
	deadLetter := redisDeadLetter(client, stream)
	// Replay this consumer's unacknowledged deliveries after a restart/failure.
	cursor := "0"
	for {
		// Results contain full captures: do not prefetch a hundred large jobs.
		items, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: group, Consumer: consumer, Streams: []string{stream, cursor}, Count: 1, Block: time.Second,
		}).Result()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == redis.Nil {
				cursor = ">"
				continue
			}
			return err
		}
		if cursor != ">" && (len(items) == 0 || len(items[0].Messages) == 0) {
			cursor = ">"
			continue
		}
		for _, batch := range items {
			for _, message := range batch.Messages {
				var deliveryErr error
				var err error
				if message.Values["message_type"] == MessageTypeJobProgress {
					var event JobProgress
					event, err = DecodeProgress(message.Values)
					if err == nil && progress != nil {
						deliveryErr = progress(ctx, message.ID, event)
					}
				} else {
					var result JobResult
					result, err = DecodeResult(message.Values)
					if err == nil {
						deliveryErr = handler(ctx, result)
					}
				}
				if err != nil {
					// Dead-letter the raw payload, ACK, keep consuming.
					payload, _ := message.Values["payload"].(string)
					slog.Error("judge result decode failed; dead-lettering",
						"messageId", message.ID, "error", err)
					if err := deadLetter(ctx, fmt.Errorf("result %s: %w", message.ID, err), payload); err != nil {
						return err
					}
					if err := client.XAck(ctx, stream, group, message.ID).Err(); err != nil {
						return err
					}
					continue
				}
				if deliveryErr != nil {
					if errors.Is(deliveryErr, ErrInvalidArtifactReference) {
						payload, _ := message.Values["payload"].(string)
						if err := deadLetter(ctx, fmt.Errorf("result %s: %w", message.ID, deliveryErr), payload); err != nil {
							return err
						}
						if err := client.XAck(ctx, stream, group, message.ID).Err(); err != nil {
							return err
						}
						continue
					}
					return deliveryErr
				}
				if err := client.XAck(ctx, stream, group, message.ID).Err(); err != nil {
					return err
				}
			}
		}
	}
}
