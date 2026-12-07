package judge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func isolatedRedis(t *testing.T) *redis.Client {
	t.Helper()
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Fatal("local stream fixture requires redis-server")
	}
	root, err := os.MkdirTemp("/tmp", "hsoj-progress-redis-")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(root, "redis.sock")
	cmd := exec.Command(binary, "--port", "0", "--unixsocket", socket, "--save", "", "--appendonly", "no")
	if err := cmd.Start(); err != nil {
		os.RemoveAll(root)
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, ContextTimeoutEnabled: true})
	t.Cleanup(func() { client.Close(); cmd.Process.Kill(); cmd.Wait(); os.RemoveAll(root) })
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for client.Ping(ctx).Err() != nil {
		select {
		case <-ctx.Done():
			t.Fatal("Redis fixture did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	return client
}

func TestResultConsumerRecoversPendingProgressBeforeNewMessages(t *testing.T) {
	client := isolatedRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	publish := func(kind string, value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.XAdd(ctx, &redis.XAddArgs{Stream: "results", Values: map[string]any{"schema_version": func() string {
			if kind == MessageTypeJobResult {
				return ResultSchemaVersion
			}
			return SchemaVersion
		}(), "message_type": kind, "payload": string(body)}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	progress := JobProgress{JobID: "job", RunID: "run", Attempt: 1, Phase: ProgressCompiling}
	publish(MessageTypeJobProgress, progress)
	unavailable := errors.New("database temporarily unavailable")
	resultHandler := func(context.Context, JobResult) error { return nil }
	err := ConsumeResults(ctx, client, "results", "api", "api-1", resultHandler, func(context.Context, string, JobProgress) error { return unavailable })
	if !errors.Is(err, unavailable) {
		t.Fatalf("handler failure was not retained: %v", err)
	}
	pending, err := client.XPending(ctx, "results", "api").Result()
	if err != nil || pending.Count != 1 {
		t.Fatal("progress acknowledged before persistence")
	}
	publish(MessageTypeJobResult, JobResult{JobID: "job", RunID: "run", Attempt: 1, Verdict: "compile_error", Message: "fixture compile diagnostic"})
	var sequence []string
	stop := errors.New("fixture complete")
	err = ConsumeResults(ctx, client, "results", "api", "api-1", func(_ context.Context, r JobResult) error {
		sequence = append(sequence, "result")
		if r.Verdict != "compile_error" {
			t.Fatal("terminal result changed")
		}
		return stop
	}, func(_ context.Context, version string, event JobProgress) error {
		if event.Phase != ProgressCompiling || version == "" {
			t.Fatal("pending progress lost its identity")
		}
		sequence = append(sequence, "progress")
		return nil
	})
	if !errors.Is(err, stop) || len(sequence) != 2 || sequence[0] != "progress" || sequence[1] != "result" {
		t.Fatalf("recovery sequence=%v err=%v", sequence, err)
	}
	pending, err = client.XPending(ctx, "results", "api").Result()
	if err != nil || pending.Count != 1 {
		t.Fatal("uncommitted terminal result acknowledged")
	}
	if count, err := client.XLen(ctx, DefaultDeadStream).Result(); err != nil || count != 0 {
		t.Fatal("valid progress was dead-lettered")
	}
}
