package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/platform/config"
)

func TestAdminJudgeRoutesDenyNonAdmin(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "access", JWTRefreshSecret: "refresh"})
	actor, token, err := s.auth.Register("judge-viewer@example.com", "password1234", "Viewer")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.auth.SetRole(actor.ID, "user"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/admin/judge/workers", ""},
		{http.MethodGet, "/admin/judge/queue", ""},
		{http.MethodPost, "/admin/judge/queue/" + uuid.NewString() + "/terminate", `{"reason":"test"}`},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			if tc.method == http.MethodPost {
				req.Header.Set("Idempotency-Key", uuid.NewString())
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			s.Router().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAdminJudgeWorkersReadsBoundedRedisTelemetry(t *testing.T) {
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server required for worker telemetry test")
	}
	root, err := os.MkdirTemp("", "hsoj-judge-redis-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "redis.sock")
	command := exec.Command(binary, "--port", "0", "--unixsocket", socket, "--save", "", "--appendonly", "no")
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = command.Process.Kill(); _ = command.Wait() }()
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, ContextTimeoutEnabled: true})
	defer client.Close()
	readyCtx, readyCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer readyCancel()
	for {
		if err = client.Ping(readyCtx).Err(); err == nil {
			break
		}
		select {
		case <-readyCtx.Done():
			t.Fatalf("redis did not become ready: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}

	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "access", JWTRefreshSecret: "refresh"})
	_, token, err := s.auth.Register("judge-admin@example.com", "password1234", "Admin")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := s.auth.ParseAccess(token)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.auth.SetRole(actor, "admin"); err != nil {
		t.Fatal(err)
	}
	s.redis = client
	workerID := uuid.NewString()
	worker := map[string]any{"id": workerID, "hostname": "judge-a", "consumer": "consumer-a", "cpus": []int{0, 2}, "concurrency": 2, "logicalCpuCount": 8, "cpuModel": "Test CPU", "hostMemoryBytes": 1024, "jobMemoryLimitBytes": 512, "workerMemoryLimitBytes": 768, "sandbox": "isolate", "startedAt": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)}
	raw, _ := json.Marshal(worker)
	staleWorker := map[string]any{"id": "worker-stale", "hostname": "judge-old", "consumer": "consumer-old", "cpus": []int{1}, "concurrency": 1, "logicalCpuCount": 8, "jobMemoryLimitBytes": 512, "sandbox": "isolate", "startedAt": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)}
	staleRaw, _ := json.Marshal(staleWorker)
	now := time.Now().UnixMilli()
	if err := client.ZAdd(context.Background(), adminJudgeWorkersKey,
		redis.Z{Score: float64(now), Member: string(raw)},
		redis.Z{Score: float64(now), Member: `{"id":"malformed"}`},
		redis.Z{Score: float64(now - 46000), Member: string(staleRaw)},
	).Err(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/judge/workers", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Data struct {
			Items []adminJudgeWorkerTelemetry `json:"items"`
			AsOf  string                      `json:"asOf"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Data.Items) != 1 || response.Data.Items[0].ID != workerID || response.Data.Items[0].LastSeenAt == "" || response.Data.Items[0].WorkerMemoryLimit != 768 || response.Data.AsOf == "" {
		t.Fatalf("unexpected telemetry response: %+v", response.Data)
	}
}
