package judge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/redis/go-redis/v9"
)

const SchemaVersion = "1"

type ObjectRef struct {
	UUID        string `json:"uuid"`
	DownloadURL string `json:"download_url"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
}

type TestCase struct {
	UUID        string    `json:"uuid"`
	CaseNo      int       `json:"case_no"`
	Input       ObjectRef `json:"input"`
	Expected    ObjectRef `json:"expected_output"`
	Checker     ObjectRef `json:"checker,omitempty"`
	Interactive bool      `json:"interactive,omitempty"`
}

type ExecutionPolicy struct {
	TimeLimitMS      int64 `json:"time_limit_ms"`
	WallTimeLimitMS  int64 `json:"wall_time_limit_ms"`
	MemoryLimitKB    int64 `json:"memory_limit_kb"`
	OutputLimitBytes int64 `json:"output_limit_bytes"`
	MaxProcesses     int   `json:"max_processes"`
	MaxParallelCases int   `json:"max_parallel_cases"`
	NetworkDisabled  bool  `json:"network_disabled"`
}

type Job struct {
	SchemaVersion string          `json:"schema_version"`
	MessageType   string          `json:"message_type"`
	JobID         string          `json:"job_id"`
	RunID         string          `json:"run_id"`
	Attempt       int             `json:"attempt"`
	ProblemType   string          `json:"problem_type"`
	Language      string          `json:"language"`
	Compiler      string          `json:"compiler_version,omitempty"`
	Isolate       string          `json:"isolate_version,omitempty"`
	Source        ObjectRef       `json:"source"`
	TestCases     []TestCase      `json:"testcases"`
	Policy        ExecutionPolicy `json:"execution_policy"`
}

type Envelope struct {
	SchemaVersion string `json:"schema_version"`
	MessageType   string `json:"message_type"`
	Payload       string `json:"payload"`
}

type CaseResult struct {
	JobID          string  `json:"job_id"`
	RunID          string  `json:"run_id"`
	CaseID         string  `json:"case_id"`
	CaseNo         int     `json:"case_no"`
	CPUId          int     `json:"cpu_id"`
	Status         string  `json:"status"`
	Verdict        string  `json:"verdict"`
	Score          float64 `json:"score"`
	TimeMS         int64   `json:"time_ms"`
	WallTimeMS     int64   `json:"wall_time_ms"`
	MemoryKB       int64   `json:"memory_kb"`
	ExitCode       int     `json:"exit_code"`
	Input          string  `json:"input,omitempty"`
	Output         string  `json:"output,omitempty"`
	Stderr         string  `json:"stderr,omitempty"`
	CheckerMessage string  `json:"checker_message,omitempty"`
	Sandbox        string  `json:"sandbox"`
}

type JobResult struct {
	JobID        string       `json:"job_id"`
	RunID        string       `json:"run_id"`
	Attempt      int          `json:"attempt"`
	Verdict      string       `json:"verdict"`
	Score        float64      `json:"score"`
	CaseCount    int          `json:"case_count"`
	TotalTimeMS  int64        `json:"total_time_ms"`
	PeakMemoryKB int64        `json:"peak_memory_kb"`
	Compiler     string       `json:"compiler_version,omitempty"`
	Isolate      string       `json:"isolate_version,omitempty"`
	CaseResults  []CaseResult `json:"case_results"`
}

func (j Job) Validate() error {
	if j.SchemaVersion != SchemaVersion || j.MessageType != "judge.job" {
		return errors.New("unsupported judge job envelope")
	}
	if j.JobID == "" || j.RunID == "" || j.Attempt < 1 || j.Language == "" {
		return errors.New("job identity, attempt, and language are required")
	}
	if err := j.Source.Validate("source"); err != nil {
		return err
	}
	if len(j.TestCases) == 0 {
		return errors.New("at least one testcase is required")
	}
	for i, tc := range j.TestCases {
		if tc.UUID == "" || tc.CaseNo != i+1 {
			return fmt.Errorf("testcase %d has invalid identity", i)
		}
		if err := tc.Input.Validate("testcase input"); err != nil {
			return err
		}
		if err := tc.Expected.Validate("testcase expected output"); err != nil {
			return err
		}
	}
	if j.Policy.MaxProcesses < 1 || j.Policy.MaxParallelCases < 1 || j.Policy.TimeLimitMS < 1 ||
		j.Policy.WallTimeLimitMS < 1 || j.Policy.MemoryLimitKB < 1 || j.Policy.OutputLimitBytes < 1 {
		return errors.New("execution limits must be positive")
	}
	return nil
}

func (o ObjectRef) Validate(name string) error {
	if o.UUID == "" || o.DownloadURL == "" || o.SizeBytes < 0 {
		return fmt.Errorf("%s must include uuid, download_url, and non-negative size_bytes", name)
	}
	u, err := url.Parse(o.DownloadURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return fmt.Errorf("%s download_url must be an HTTP(S) URL without credentials", name)
	}
	if len(o.SHA256) != sha256.Size*2 {
		return fmt.Errorf("%s sha256 must be a 64-character hex digest", name)
	}
	if _, err := hex.DecodeString(strings.ToLower(o.SHA256)); err != nil {
		return fmt.Errorf("%s sha256 must be hexadecimal", name)
	}
	return nil
}

func (j Job) IdempotencyKey() string { return fmt.Sprintf("%s:%d", j.JobID, j.Attempt) }
func EncodeEnvelope(messageType string, value any) (string, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(Envelope{SchemaVersion: SchemaVersion, MessageType: messageType, Payload: string(payload)})
	return string(raw), err
}
func DecodeJob(values map[string]any) (Job, error) {
	raw, ok := values["payload"].(string)
	if !ok || raw == "" {
		return Job{}, errors.New("judge stream message payload is required")
	}
	var env Envelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return Job{}, fmt.Errorf("decode envelope: %w", err)
	}
	if env.SchemaVersion != SchemaVersion || env.MessageType != "judge.job" {
		return Job{}, errors.New("unsupported judge job envelope")
	}
	var job Job
	if err := json.Unmarshal([]byte(env.Payload), &job); err != nil {
		return Job{}, fmt.Errorf("decode job: %w", err)
	}
	if err := job.Validate(); err != nil {
		return Job{}, err
	}
	return job, nil
}

func PublishJob(ctx context.Context, client *redis.Client, stream string, job Job) (string, error) {
	if client == nil {
		return "", errors.New("redis client is not configured")
	}
	if err := job.Validate(); err != nil {
		return "", err
	}
	envelope, err := EncodeEnvelope("judge.job", job)
	if err != nil {
		return "", err
	}
	return client.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{
		"schema_version": SchemaVersion, "message_type": "judge.job", "payload": envelope,
	}}).Result()
}
