package judge

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

type ResultHandler func(context.Context, Envelope) error

// ConsumeResults ACKs only after the API has durably handled a result message.
// Persistence and authorization remain API responsibilities; this package only
// owns the Redis delivery contract.
func ConsumeResults(ctx context.Context, client *redis.Client, stream, group, consumer string, handler ResultHandler) error {
	if client == nil || handler == nil {
		return fmt.Errorf("redis client and result handler are required")
	}
	if err := ensureGroup(ctx, client, stream, group); err != nil {
		return err
	}
	for {
		items, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: group, Consumer: consumer, Streams: []string{stream, ">"}, Count: 10, Block: time.Second,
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
		for _, batch := range items {
			for _, message := range batch.Messages {
				raw, ok := message.Values["payload"].(string)
				if !ok {
					return fmt.Errorf("result message %s has no payload", message.ID)
				}
				var envelope Envelope
				if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
					return fmt.Errorf("decode result %s: %w", message.ID, err)
				}
				if err := handler(ctx, envelope); err != nil {
					return err
				}
				if err := client.XAck(ctx, stream, group, message.ID).Err(); err != nil {
					return err
				}
			}
		}
	}
}
