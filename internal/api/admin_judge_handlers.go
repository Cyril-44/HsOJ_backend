package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
)

const adminJudgeWorkersKey = "oj:judge:workers"

type adminJudgeWorkerTelemetry struct {
	ID                  string `json:"id"`
	Hostname            string `json:"hostname"`
	Consumer            string `json:"consumer"`
	CPUs                []int  `json:"cpus"`
	Concurrency         int    `json:"concurrency"`
	LogicalCPUs         int    `json:"logicalCpuCount"`
	CPUModel            string `json:"cpuModel,omitempty"`
	HostMemoryBytes     int64  `json:"hostMemoryBytes,omitempty"`
	JobMemoryLimitBytes int64  `json:"jobMemoryLimitBytes"`
	WorkerMemoryLimit   int64  `json:"workerMemoryLimitBytes,omitempty"`
	Sandbox             string `json:"sandbox"`
	StartedAt           string `json:"startedAt"`
	LastSeenAt          string `json:"lastSeenAt"`
}

func (s *Server) adminJudgeWorkers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.redis == nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "judge_telemetry_unavailable", "worker telemetry is unavailable", nil)
		return
	}
	now := time.Now().UTC()
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	rows, err := s.redis.ZRevRangeByScoreWithScores(ctx, adminJudgeWorkersKey, &redis.ZRangeBy{
		Min: strconv.FormatInt(now.Add(-45*time.Second).UnixMilli(), 10), Max: strconv.FormatInt(now.UnixMilli(), 10), Offset: 0, Count: 201,
	}).Result()
	if err != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "judge_telemetry_unavailable", "worker telemetry is unavailable", nil)
		return
	}
	if len(rows) > 200 {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "judge_telemetry_over_limit", "worker telemetry exceeds the supported limit", nil)
		return
	}
	items := make([]adminJudgeWorkerTelemetry, 0, len(rows))
	for _, row := range rows {
		raw, ok := row.Member.(string)
		if !ok {
			continue
		}
		var item adminJudgeWorkerTelemetry
		if json.Unmarshal([]byte(raw), &item) != nil || !validAdminJudgeWorker(item) {
			continue
		}
		if row.Score <= 0 {
			continue
		}
		item.LastSeenAt = time.UnixMilli(int64(row.Score)).UTC().Format(time.RFC3339)
		items = append(items, item)
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items, "asOf": now.Format(time.RFC3339)})
}

func validAdminJudgeWorker(v adminJudgeWorkerTelemetry) bool {
	if v.ID == "" || v.Hostname == "" || v.Consumer == "" || len(v.CPUs) == 0 || v.Concurrency <= 0 || v.Concurrency > len(v.CPUs) || v.LogicalCPUs <= 0 || v.JobMemoryLimitBytes <= 0 || v.Sandbox == "" || v.StartedAt == "" {
		return false
	}
	if _, err := uuid.Parse(v.ID); err != nil {
		return false
	}
	if _, err := time.Parse(time.RFC3339, v.StartedAt); err != nil {
		return false
	}
	if v.HostMemoryBytes < 0 || v.WorkerMemoryLimit < 0 {
		return false
	}
	seen := make(map[int]struct{}, len(v.CPUs))
	for _, cpu := range v.CPUs {
		if cpu < 0 {
			return false
		}
		if _, exists := seen[cpu]; exists {
			return false
		}
		seen[cpu] = struct{}{}
	}
	return true
}

func (s *Server) adminJudgeQueue(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	page, pageSize := parsePageParams(r, 50, 100)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" && status != "queued" && status != "running" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "status must be queued or running", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	result, err := s.judgeService.AdminJudgeQueue(ctx, page, pageSize, status)
	if err != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "judge_unavailable", "judge queue is unavailable", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}

func (s *Server) adminTerminateJudgeJob(w http.ResponseWriter, r *http.Request) {
	jobID, err := uuid.Parse(chi.URLParam(r, "jobId"))
	if err != nil || jobID == uuid.Nil || strings.ToLower(chi.URLParam(r, "jobId")) != jobID.String() {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "jobId must be a UUID", nil)
		return
	}
	actor, ok := s.auth.ContextUser(r.Context())
	if !ok {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "active platform administrator required", nil)
		return
	}
	current, exists := s.auth.UserByID(actor.ID)
	if !exists || !current.IsActive {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "active platform administrator required", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "a non-empty reason is required", nil)
		return
	}
	reason := strings.TrimSpace(input.Reason)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	result, err := s.judgeService.TerminateJudgeJob(ctx, actor.ID, jobID, reason, func(signalCtx context.Context, id uuid.UUID) error {
		if s.redis == nil {
			return judge.ErrJudgeUnavailable
		}
		boundedSignalCtx, signalCancel := context.WithTimeout(signalCtx, 2*time.Second)
		defer signalCancel()
		return s.redis.SAdd(boundedSignalCtx, "oj:judge:terminated", id.String()).Err()
	})
	switch {
	case err == nil:
		httpx.Write(w, r, http.StatusOK, result)
	case errors.Is(err, judge.ErrJudgeJobNotActive):
		httpx.Fail(w, r, http.StatusConflict, "judge_job_not_active", "job is not queued or running", nil)
	case errors.Is(err, judge.ErrJudgeUnavailable), errors.Is(err, context.DeadlineExceeded):
		httpx.Fail(w, r, http.StatusServiceUnavailable, "judge_unavailable", "judge job could not be terminated", nil)
	case errors.Is(err, judge.ErrSubmissionNotFound):
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "judge job was not found", nil)
	default:
		httpx.Fail(w, r, http.StatusServiceUnavailable, "judge_unavailable", "judge job could not be terminated", nil)
	}
}
