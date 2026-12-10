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
type ProgressUpdate struct {
	Version string
	Event   JobProgress
}

// Updates in a group belong to the same job and follow Redis stream order.
type ProgressHandler func(context.Context, []ProgressUpdate) error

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
	// Read terminal messages individually to bound memory. Progress is small
	// (at most 4 KiB per message) and may share a durable write per job.
	const maxUpdates = 64
	var buffered []ProgressUpdate
	var flushAt time.Time
	flush := func() error {
		if len(buffered) == 0 {
			return nil
		}
		byJob := make(map[string][]ProgressUpdate)
		var order []string
		for _, u := range buffered {
			if _, exists := byJob[u.Event.JobID]; !exists {
				order = append(order, u.Event.JobID)
			}
			byJob[u.Event.JobID] = append(byJob[u.Event.JobID], u)
		}
		for _, jobID := range order {
			updates := byJob[jobID]
			if progress != nil {
				if err := progress(ctx, updates); err != nil {
					return err
				}
			}
			ids := make([]string, len(updates))
			for i, u := range updates {
				ids[i] = u.Version
			}
			if err := client.XAck(ctx, stream, group, ids...).Err(); err != nil {
				return err
			}
		}
		buffered = buffered[:0]
		return nil
	}
	// Replay pending deliveries before accepting new ones. Advance this cursor
	// even while buffering so an unacknowledged message is not read twice.
	cursor := "0"
	for {
		block := time.Second
		if len(buffered) > 0 {
			block = -1
		}
		items, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: group, Consumer: consumer, Streams: []string{stream, cursor}, Count: 1, Block: block,
		}).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		if len(items) == 0 || len(items[0].Messages) == 0 {
			if err := flush(); err != nil {
				return err
			}
			cursor = ">"
			continue
		}
		msg := items[0].Messages[0]
		if cursor != ">" {
			cursor = msg.ID
		}
		if msg.Values["message_type"] == MessageTypeJobProgress {
			var event JobProgress
			event, err = DecodeProgress(msg.Values)
			if err == nil {
				if len(buffered) == 0 {
					flushAt = time.Now().Add(40 * time.Millisecond)
				}
				buffered = append(buffered, ProgressUpdate{Version: msg.ID, Event: event})
				if len(buffered) >= maxUpdates || time.Now().After(flushAt) {
					if err := flush(); err != nil {
						return err
					}
				}
				continue
			}
		} else {
			if err := flush(); err != nil {
				return err
			}
			var result JobResult
			result, err = DecodeResult(msg.Values)
			if err == nil {
				err = handler(ctx, result)
				if err != nil && !errors.Is(err, ErrInvalidArtifactReference) {
					return err
				}
			}
		}
		if err != nil {
			if flushErr := flush(); flushErr != nil {
				return flushErr
			}
			payload, _ := msg.Values["payload"].(string)
			slog.Error("invalid judge delivery", "messageId", msg.ID, "error", err)
			if err := deadLetter(ctx, fmt.Errorf("result %s: %w", msg.ID, err), payload); err != nil {
				return err
			}
		}
		if err := client.XAck(ctx, stream, group, msg.ID).Err(); err != nil {
			return err
		}
	}
}
