package judge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// SchemaVersion is the wire schema shared with judge-worker v2.  The Redis
// message carries schema_version/message_type as XADD fields and payload is
// the domain object itself — never a nested envelope (the worker parses the
// payload with DisallowUnknownFields and rejects unknown fields).
const SchemaVersion = "2"

const (
	MessageTypeJob       = "judge.job"
	MessageTypeJobResult = "judge.job_result"
	TransferKindTempFile = "temp_file"
	TransferKindTempDir  = "temp_directory"
	// TempRootPrefix is the dedicated bootstrap transfer root; the worker
	// re-verifies that root_path equals /tmp/problem/<submission_id>/<revision_no>.
	TempRootPrefix = "/tmp/problem"
)

// WireLanguages are the executor language slugs defined by the worker.
var WireLanguages = map[string]bool{"go": true, "cpp": true, "c": true, "python": true}

// wireLanguage maps internal language slugs onto the worker's table.
var wireLanguageAliases = map[string]string{
	"python3": "python", "go": "go", "cpp17": "cpp", "c": "c", "cpp": "cpp", "python": "python",
}

func WireLanguage(internal string) (string, bool) {
	wire, ok := wireLanguageAliases[strings.ToLower(strings.TrimSpace(internal))]
	return wire, ok && WireLanguages[wire]
}

var safeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// AssetRef is the v2 object reference: a transfer reference plus integrity
// metadata.  UUID/download_url/config fields from v1 no longer exist.
type AssetRef struct {
	TransferKind string `json:"transfer_kind"`
	Path         string `json:"path,omitempty"`
	SHA256       string `json:"sha256"`
	SizeBytes    int64  `json:"size_bytes"`
}

// Checker selects the comparison strategy.  nil means the default
// byte-exact comparison; "token" ignores all whitespace (recommended for
// fixtures that may differ in trailing newlines).
type Checker struct {
	Kind                     string `json:"kind"` // token | exact
	IgnoreTrailingWhitespace bool   `json:"ignore_trailing_whitespace,omitempty"`
}

func TokenChecker() *Checker { return &Checker{Kind: "token"} }

type Test struct {
	CaseID         string    `json:"case_id"`
	Checker        *Checker  `json:"checker,omitempty"`
	Input          *AssetRef `json:"input,omitempty"`
	ExpectedOutput *AssetRef `json:"expected_output,omitempty"`
}

type Limits struct {
	CPUMs       int64 `json:"cpu_ms"`
	WallMs      int64 `json:"wall_ms"`
	MemoryBytes int64 `json:"memory_bytes"`
	OutputBytes int64 `json:"output_bytes"`
	Processes   int   `json:"processes"`
}

type TransferConfig struct {
	Kind     string `json:"kind"`
	RootPath string `json:"root_path"`
}

// Job is the judge.job payload (schema_version 2).  It marshals to exactly
// the fields below; schema_version/message_type live in the XADD fields.
type Job struct {
	JobID        string          `json:"job_id"`
	SubmissionID string          `json:"submission_id"`
	RevisionNo   int             `json:"revision_no"`
	RunID        string          `json:"run_id"`
	Attempt      int             `json:"attempt"`
	ProblemID    string          `json:"problem_id"`
	ProblemType  string          `json:"problem_type"`
	Language     string          `json:"language"` // go | cpp | c | python
	Source       AssetRef        `json:"source"`
	Tests        []Test          `json:"tests"`
	Limits       Limits          `json:"limits"`
	Transfer     *TransferConfig `json:"transfer,omitempty"`
}

// CaseResult mirrors the worker's per-test report.  Field aliases follow
// the deployed v2 worker: status is optional (verdict carries the verdict),
// memory arrives as peak_memory_kb (memory_kb is accepted as a legacy
// alias), and output_bytes/message are informational.
type CaseResult struct {
	JobID          string  `json:"job_id"`
	RunID          string  `json:"run_id"`
	CaseID         string  `json:"case_id"`
	CaseNo         int     `json:"case_no"`
	CPUId          int     `json:"cpu_id,omitempty"`
	Status         string  `json:"status,omitempty"`
	Verdict        string  `json:"verdict"`
	Score          float64 `json:"score"`
	TimeMS         int64   `json:"time_ms"`
	WallTimeMS     int64   `json:"wall_time_ms,omitempty"`
	MemoryKB       int64   `json:"memory_kb,omitempty"`
	PeakMemoryKB   int64   `json:"peak_memory_kb,omitempty"`
	OutputBytes    int64   `json:"output_bytes,omitempty"`
	ExitCode       int     `json:"exit_code,omitempty"`
	Input          string  `json:"input,omitempty"`
	Output         string  `json:"output,omitempty"`
	Stderr         string  `json:"stderr,omitempty"`
	CheckerMessage string  `json:"checker_message,omitempty"`
	Message        string  `json:"message,omitempty"`
	Feed           string  `json:"feed,omitempty"`
	Sandbox        string  `json:"sandbox,omitempty"`
}

type JobResult struct {
	JobID        string       `json:"job_id"`
	SubmissionID string       `json:"submission_id,omitempty"`
	RevisionNo   int          `json:"revision_no,omitempty"`
	RunID        string       `json:"run_id"`
	Attempt      int          `json:"attempt"`
	ProblemID    string       `json:"problem_id,omitempty"`
	Verdict      string       `json:"verdict"`
	Score        float64      `json:"score"`
	CaseCount    int          `json:"case_count"`
	TotalTimeMS  int64        `json:"total_time_ms"`
	PeakMemoryKB int64        `json:"peak_memory_kb"`
	Compiler     string       `json:"compiler_version,omitempty"`
	Isolate      string       `json:"isolate_version,omitempty"`
	Message      string       `json:"message,omitempty"`
	CompileError string       `json:"compile_error,omitempty"`
	Sandbox      string       `json:"sandbox,omitempty"`
	StartedAt    *time.Time   `json:"started_at,omitempty"`
	FinishedAt   *time.Time   `json:"finished_at,omitempty"`
	CaseResults  []CaseResult `json:"case_results"`
}

func (j Job) Validate() error {
	for name, id := range map[string]string{
		"job_id": j.JobID, "submission_id": j.SubmissionID, "run_id": j.RunID,
		"problem_id": j.ProblemID, "problem_type": j.ProblemType,
	} {
		if !safeIDPattern.MatchString(id) {
			return fmt.Errorf("%s must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$", name)
		}
	}
	if j.Attempt < 1 || j.RevisionNo < 1 {
		return errors.New("attempt and revision_no must be positive")
	}
	if !WireLanguages[j.Language] {
		return fmt.Errorf("language %q is not in the worker language table (go/cpp/c/python)", j.Language)
	}
	if err := j.Source.Validate("source"); err != nil {
		return err
	}
	if len(j.Tests) == 0 {
		return errors.New("at least one test is required")
	}
	seen := make(map[string]struct{}, len(j.Tests))
	for i, test := range j.Tests {
		if !safeIDPattern.MatchString(test.CaseID) {
			return fmt.Errorf("tests[%d].case_id is invalid", i)
		}
		if _, duplicate := seen[test.CaseID]; duplicate {
			return fmt.Errorf("tests[%d].case_id is duplicated", i)
		}
		seen[test.CaseID] = struct{}{}
		if test.Checker != nil && test.Checker.Kind != "token" && test.Checker.Kind != "exact" {
			return fmt.Errorf("tests[%d].checker kind must be token or exact", i)
		}
		if test.Input != nil {
			if err := test.Input.Validate(fmt.Sprintf("tests[%d].input", i)); err != nil {
				return err
			}
		}
		if test.ExpectedOutput != nil {
			if err := test.ExpectedOutput.Validate(fmt.Sprintf("tests[%d].expected_output", i)); err != nil {
				return err
			}
		}
	}
	if j.Limits.CPUMs < 1 || j.Limits.WallMs < 1 || j.Limits.MemoryBytes < 1 ||
		j.Limits.OutputBytes < 1 || j.Limits.Processes < 1 {
		return errors.New("limits must be positive")
	}
	if j.Transfer != nil {
		if err := j.Transfer.Validate(j.SubmissionID, j.RevisionNo); err != nil {
			return err
		}
	}
	return nil
}

func (a AssetRef) Validate(name string) error {
	if a.TransferKind != TransferKindTempFile {
		return fmt.Errorf("%s has an unsupported transfer_kind", name)
	}
	if err := validateTempRelativePath(a.Path); err != nil {
		return fmt.Errorf("%s %w", name, err)
	}
	if !sha256Pattern.MatchString(a.SHA256) {
		return fmt.Errorf("%s sha256 must be 64 lowercase hex characters", name)
	}
	if a.SizeBytes < 0 {
		return fmt.Errorf("%s size_bytes must be non-negative", name)
	}
	return nil
}

func (t TransferConfig) Validate(submissionID string, revisionNo int) error {
	if t.Kind != TransferKindTempDir {
		return fmt.Errorf("unsupported transfer kind %q", t.Kind)
	}
	expected := filepath.Join(TempRootPrefix, submissionID, strconv.Itoa(revisionNo))
	if t.RootPath != expected {
		return fmt.Errorf("transfer.root_path must be %s (must match submission_id/revision_no)", expected)
	}
	return nil
}

// validateTempRoot constrains the bootstrap transfer root to a dedicated
// per-submission directory below /tmp/problem (symlink checks included).
func validateTempRoot(root string) error {
	if root == "" || !filepath.IsAbs(root) {
		return errors.New("temporary transfer root must be absolute")
	}
	clean := filepath.Clean(root)
	if clean != root || clean == TempRootPrefix || clean == "/tmp" || !strings.HasPrefix(clean, TempRootPrefix+"/") {
		return errors.New("temporary transfer root must be a dedicated path below /tmp/problem")
	}
	return nil
}

func validateTempRelativePath(path string) error {
	if path == "" || filepath.IsAbs(path) {
		return errors.New("temporary transfer path must be relative")
	}
	clean := filepath.Clean(path)
	if clean != path || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return errors.New("temporary transfer path must not escape its root")
	}
	return nil
}

// ResolveTempObject resolves an asset reference inside the job's transfer
// root after symlink checks; reserved for executors, never user-facing.
func (j Job) ResolveTempObject(ref AssetRef) (string, error) {
	if j.Transfer == nil || j.Transfer.Kind != TransferKindTempDir {
		return "", errors.New("job does not use temporary-directory transfer")
	}
	if err := j.Transfer.Validate(j.SubmissionID, j.RevisionNo); err != nil {
		return "", err
	}
	if err := ref.Validate("object"); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(j.Transfer.RootPath)
	if err != nil {
		return "", err
	}
	path, err := filepath.EvalSymlinks(filepath.Join(root, ref.Path))
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(path, root+string(filepath.Separator)) {
		return "", errors.New("object path escapes its temporary transfer root")
	}
	return path, nil
}

func (j Job) IdempotencyKey() string { return fmt.Sprintf("%s:%d", j.JobID, j.Attempt) }

// decodeStrict mirrors the worker's DisallowUnknownFields parsing so the
// publisher catches unknown-field violations before they hit the stream.
func decodeStrict(raw string, target any) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		return errors.New("payload contains more than one JSON value")
	}
	return nil
}

func streamHeaders(values map[string]any, messageType string) error {
	version, _ := values["schema_version"].(string)
	kind, _ := values["message_type"].(string)
	if version != SchemaVersion || kind != messageType {
		return fmt.Errorf("unsupported judge stream headers (want schema_version=%s message_type=%s)", SchemaVersion, messageType)
	}
	return nil
}

// DecodeJob parses a judge.job XADD message: payload is the Job object
// itself, with no nested envelope.
func DecodeJob(values map[string]any) (Job, error) {
	if err := streamHeaders(values, MessageTypeJob); err != nil {
		return Job{}, err
	}
	raw, ok := values["payload"].(string)
	if !ok || raw == "" {
		return Job{}, errors.New("judge stream message payload is required")
	}
	var job Job
	if err := decodeStrict(raw, &job); err != nil {
		return Job{}, fmt.Errorf("decode job: %w", err)
	}
	if err := job.Validate(); err != nil {
		return Job{}, err
	}
	return job, nil
}

// DecodeResult parses a judge.job_result XADD message (payload is the
// JobResult object itself).  Unlike jobs — where the worker's strict
// DisallowUnknownFields parser is normative — results flow from external
// workers back to the API, so decoding is deliberately tolerant: unknown
// fields from newer workers are ignored instead of killing the consumer.
func DecodeResult(values map[string]any) (JobResult, error) {
	if err := streamHeaders(values, MessageTypeJobResult); err != nil {
		return JobResult{}, err
	}
	raw, ok := values["payload"].(string)
	if !ok || raw == "" {
		return JobResult{}, errors.New("judge result payload is required")
	}
	var result JobResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return JobResult{}, fmt.Errorf("decode result: %w", err)
	}
	if result.JobID == "" || result.RunID == "" || result.Attempt < 1 {
		return JobResult{}, errors.New("result identity is invalid")
	}
	if result.SubmissionID != "" && !safeIDPattern.MatchString(result.SubmissionID) {
		return JobResult{}, errors.New("result submission_id is invalid")
	}
	return result, nil
}

// PublishJob XADDs one judge.job message.  The Job object is the payload
// itself; schema_version/message_type ride as XADD fields per protocol v2.
func PublishJob(ctx context.Context, client *redis.Client, stream string, job Job) (string, error) {
	if client == nil {
		return "", errors.New("redis client is not configured")
	}
	if err := job.Validate(); err != nil {
		return "", err
	}
	payload, err := json.Marshal(job)
	if err != nil {
		return "", err
	}
	// Self-check: the payload must survive the worker's strict parser.
	var roundTrip Job
	if err := decodeStrict(string(payload), &roundTrip); err != nil {
		return "", fmt.Errorf("job payload is not protocol-clean: %w", err)
	}
	return client.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJob, "payload": string(payload),
	}}).Result()
}

// PublishResult XADDs one judge.job_result message (same envelope rules).
func PublishResult(ctx context.Context, client *redis.Client, stream string, result JobResult) (string, error) {
	if client == nil {
		return "", errors.New("redis client is not configured")
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	return client.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJobResult, "payload": string(payload),
	}}).Result()
}
