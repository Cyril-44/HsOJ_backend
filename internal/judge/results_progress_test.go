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
	err := ConsumeResults(ctx, client, "results", "api", "api-1", resultHandler, func(context.Context, []ProgressUpdate) error { return unavailable })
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
	}, func(_ context.Context, updates []ProgressUpdate) error {
		if len(updates) != 1 || updates[0].Event.Phase != ProgressCompiling || updates[0].Version == "" {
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

func TestResultConsumerGroupsInterleavedProgressBeforeTerminal(t *testing.T) {
	client := isolatedRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < 12; i++ {
		p := JobProgress{JobID: []string{"one", "two"}[i%2], RunID: "run", Attempt: 1, Phase: ProgressCompiled}
		raw, _ := json.Marshal(p)
		if err := client.XAdd(ctx, &redis.XAddArgs{Stream: "updates", Values: map[string]any{"schema_version": SchemaVersion, "message_type": MessageTypeJobProgress, "payload": string(raw)}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(JobResult{JobID: "one", RunID: "run", Attempt: 1, Verdict: "compile_error", Message: "fixture"})
	if err := client.XAdd(ctx, &redis.XAddArgs{Stream: "updates", Values: map[string]any{"schema_version": ResultSchemaVersion, "message_type": MessageTypeJobResult, "payload": string(raw)}}).Err(); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("end fixture")
	last := map[string]string{}
	counts := map[string]int{}
	err := ConsumeResults(ctx, client, "updates", "api", "fixture", func(context.Context, JobResult) error {
		if counts["one"] != 6 || counts["two"] != 6 {
			t.Fatalf("terminal passed progress: %v", counts)
		}
		return stop
	}, func(_ context.Context, updates []ProgressUpdate) error {
		job := updates[0].Event.JobID
		for _, u := range updates {
			if u.Event.JobID != job || !newerProgress(u.Version, last[job]) {
				t.Fatal("progress order or identity changed")
			}
			last[job] = u.Version
			counts[job]++
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	pending, err := client.XPending(ctx, "updates", "api").Result()
	if err != nil || pending.Count != 1 {
		t.Fatalf("uncommitted terminal missing from pending: %v %v", pending, err)
	}
}
