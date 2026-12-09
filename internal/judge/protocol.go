package judge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// SchemaVersion is the job/progress schema. Terminal results have their own
// version because v4 replaces inline captures with private object references.
// The Redis message carries schema_version/message_type as XADD fields and
// payload is the domain object itself — never a nested envelope.
//
// Protocol v3 replaced the /tmp bootstrap-directory transfer with an object
// store exchange: the job carries a table of file uuids (with object keys and
// integrity digests) plus a storage endpoint pointer, and the worker pulls
// the bytes itself using its own credentials.
const SchemaVersion = "3"
const ResultSchemaVersion = "4"

const (
	MessageTypeJob       = "judge.job"
	MessageTypeJobResult = "judge.job_result"
)

// WireLanguages are the executor language slugs defined by the worker.
var WireLanguages = map[string]bool{"go": true, "cpp": true, "c": true, "python": true, "java": true, "pascal": true}

// WireLanguage resolves a "lang/version" reference to the worker's executor
// slug; the version rides in job_language_version.
func WireLanguage(internal string) (string, bool) {
	ref := strings.ToLower(strings.TrimSpace(internal))
	if i := strings.IndexByte(ref, '/'); i >= 0 {
		ref = ref[:i]
	}
	return ref, WireLanguages[ref]
}

// WireLanguageVersion extracts the version part of "cpp/11" ("11").
func WireLanguageVersion(internal string) string {
	ref := strings.ToLower(strings.TrimSpace(internal))
	if i := strings.IndexByte(ref, '/'); i >= 0 {
		return ref[i+1:]
	}
	return ""
}

// Problem types understood by the worker.
var ProblemTypes = map[string]bool{
	"traditional": true, "interactive": true, "communication": true,
	"output_only": true, "tc_class": true,
}

// File kinds: every entry of the job's file table is tagged so config
// references can be kind-checked.
var FileKinds = map[string]bool{
	"source": true, "input": true, "answer": true, "checker": true,
	"interactor": true, "harness": true, "header": true, "wrap": true,
}

var safeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var headerNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

// StorageEndpoint points the worker at the object store backing the file
// table.  Credentials never ride on the job — the worker holds its own.
type StorageEndpoint struct {
	Kind     string `json:"kind"` // minio
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
	UseSSL   bool   `json:"use_ssl"`
}

// File is one entry of the job's file table: a storage file uuid, its
// object key and integrity metadata.  The worker verifies sha256/bytes after
// download.
type File struct {
	ID        string `json:"id"` // storage file uuid
	Kind      string `json:"kind"`
	ObjectKey string `json:"object_key"`
	SHA256    string `json:"sha256"`
	Bytes     int64  `json:"bytes"`
}

// SourceRole distinguishes the submission's own source from the partner
// source of dual-source communication problems.
const (
	SourceRoleMain    = "main"
	SourceRolePartner = "partner"

	// FileWrap is the wrap-fragment file kind (per-source compile fragments).
	FileWrap = "wrap"
)

type Source struct {
	Role   string `json:"role"` // main | partner
	FileID string `json:"file_id"`
	// Prepend/Append 是该源码专属的编译包装片段（双源通信题）。
	PrependFileID string `json:"prepend_file_id,omitempty"`
	AppendFileID  string `json:"append_file_id,omitempty"`
}

type Test struct {
	// Empty for an output-only case whose required answer was never submitted.
	// This is a wrong answer, distinct from submitting an empty file.
	Submission        string `json:"submission,omitempty"`
	RecordInteraction *bool  `json:"record_interaction,omitempty"`
	CaseID            string `json:"case_id"`
	Input             string `json:"input,omitempty"`  // file table id
	Answer            string `json:"answer,omitempty"` // file table id
	// Limits 覆盖该测试点的 job 级限制（组级时空）；nil = 沿用
	// job 级。Worker 严格校验任务字段，协议变更需同步发布。
	Limits *Limits `json:"limits,omitempty"`
	// Group identifies the subtask for fair case scheduling. Scoring and
	// dependencies let the Worker skip known no-credit cases before they start.
	Group     int    `json:"group,omitempty"`
	Scoring   string `json:"scoring,omitempty"`
	DependsOn []int  `json:"depends_on,omitempty"`
}

type Limits struct {
	CPUMs       int64 `json:"cpu_ms"`
	WallMs      int64 `json:"wall_ms"`
	MemoryBytes int64 `json:"memory_bytes"`
	OutputBytes int64 `json:"output_bytes"`
	Processes   int   `json:"processes"`
}

type FileRef struct {
	FileID string `json:"file_id"`
}

// CheckerConfig selects the comparison strategy for traditional and
// output-only problems: "default" (built-in comparison), "token"
// (whitespace-insensitive) or "testlib" (custom testlib-compatible
// checker.cpp provided as a file).
type CheckerConfig struct {
	Kind   string   `json:"kind"`
	Source *FileRef `json:"source,omitempty"` // required iff kind=testlib
}

// CommunicationConfig selects the communication layout: single_source means
// one user program run once, with an optional linked harness; dual_source
// and shared_source run A then B with one live interactor and separate streams.
type CommunicationConfig struct {
	Mode    string   `json:"mode"`              // single_source | dual_source
	Harness *FileRef `json:"harness,omitempty"` // optional linked harness in single_source
}

type HeaderFile struct {
	Name   string `json:"name"`
	FileID string `json:"file_id"`
}

// WrapConfig names the file-table fragments the worker concatenates around
// the user source at compile time.
type WrapConfig struct {
	Prepend *FileRef `json:"prepend,omitempty"`
	Append  *FileRef `json:"append,omitempty"`
}

// JobConfig carries the per-problem judge configuration; every code asset is
// referenced by file-table id, never inlined.
type JobConfig struct {
	Checker       *CheckerConfig       `json:"checker,omitempty"`
	Interactor    *FileRef             `json:"interactor,omitempty"`
	Communication *CommunicationConfig `json:"communication,omitempty"`
	Headers       []HeaderFile         `json:"headers,omitempty"`
	Wrap          *WrapConfig          `json:"wrap,omitempty"`
	// FileIO redirects traditional-problem stdin/stdout to named files
	// staged inside the case sandbox.
	FileIO *FileIOConfig `json:"file_io,omitempty"`
	// Judge tunes interactor-side judging (interactive/communication).
	Judge *JudgeOptions `json:"judge,omitempty"`
}

// JudgeOptions: the interactor itself decides the score; ScoreMax is the
// quitp upper bound (0 = default 1, i.e. a [0,1] ratio).
type JudgeOptions struct {
	ScoreMax float64 `json:"score_max,omitempty"`
}

// FileIOConfig names the sandbox files the submission reads/writes.
type FileIOConfig struct {
	Input  string `json:"input"`
	Output string `json:"output"`
}

// Job is the judge.job payload (schema_version 3). It marshals to exactly
// the fields below; schema_version/message_type live in the XADD fields.
type Job struct {
	// Priority controls admission order only and is never part of the worker protocol.
	Priority     int    `json:"-"`
	JobID        string `json:"job_id"`
	SubmissionID string `json:"submission_id"`
	RunID        string `json:"run_id"`
	Attempt      int    `json:"attempt"`
	RunOnly      bool   `json:"run_only,omitempty"`
	ProblemID    string `json:"problem_id"`
	ProblemType  string `json:"problem_type"` // traditional|interactive|communication|output_only
	Language     string `json:"language"`     // go | cpp | c | python | java | pascal
	// LanguageVersion is the secondary selector ("11" for cpp, "8" for
	// java; empty for version-less executors).
	LanguageVersion string `json:"language_version,omitempty"`
	// LanguageOptions carries problem-pinned compile flags ("-O2" etc.);
	// the worker appends them verbatim to its compile argv.
	LanguageOptions string          `json:"language_options,omitempty"`
	Sources         []Source        `json:"sources"`
	Tests           []Test          `json:"tests"`
	Limits          Limits          `json:"limits"`
	Config          JobConfig       `json:"config"`
	Files           []File          `json:"files"`
	Storage         StorageEndpoint `json:"storage"`
}

// CaseResult mirrors the worker's per-test report: verdict carries the
// outcome, memory arrives as peak_memory_kb, output_bytes/message are
// informational.
type CaseResult struct {
	OutputPreview         *CaseArtifactPreview `json:"output_preview,omitempty"`
	FeedPreview           *CaseArtifactPreview `json:"feed_preview,omitempty"`
	StageAOutputPreview   *CaseArtifactPreview `json:"stage_a_output_preview,omitempty"`
	StderrPreview         *CaseArtifactPreview `json:"stderr_preview,omitempty"`
	CheckerOutputPreview  *CaseArtifactPreview `json:"checker_output_preview,omitempty"`
	OutputFile            *ArtifactRef         `json:"output_file,omitempty"`
	FeedFile              *ArtifactRef         `json:"feed_file,omitempty"`
	StageAOutputFile      *ArtifactRef         `json:"stage_a_output_file,omitempty"`
	StderrFile            *ArtifactRef         `json:"stderr_file,omitempty"`
	CheckerOutputFile     *ArtifactRef         `json:"checker_output_file,omitempty"`
	OutputTruncated       bool                 `json:"output_truncated,omitempty"`
	FeedTruncated         bool                 `json:"feed_truncated,omitempty"`
	StageAOutputTruncated bool                 `json:"stage_a_output_truncated,omitempty"`
	JobID                 string               `json:"job_id"`
	RunID                 string               `json:"run_id"`
	CaseID                string               `json:"case_id"`
	CaseNo                int                  `json:"case_no"`
	CPUId                 int                  `json:"cpu_id,omitempty"`
	Verdict               string               `json:"verdict"`
	Score                 float64              `json:"score"`
	StageATimeMS          *int64               `json:"stage_a_time_ms,omitempty"`
	StageBTimeMS          *int64               `json:"stage_b_time_ms,omitempty"`
	TimeMS                int64                `json:"time_ms"`
	WallTimeMS            int64                `json:"wall_time_ms,omitempty"`
	PeakMemoryKB          int64                `json:"peak_memory_kb,omitempty"`
	OutputBytes           int64                `json:"output_bytes,omitempty"`
	ExitCode              int                  `json:"exit_code,omitempty"`
	CheckerMessage        string               `json:"checker_message,omitempty"`
	Message               string               `json:"message,omitempty"`
	Sandbox               string               `json:"sandbox,omitempty"`
}

// CaseArtifactPreview is the bounded inline prefix for a generated per-case
// artifact. Bytes describes the complete capture, not the preview string.
type CaseArtifactPreview struct {
	Preview   string `json:"preview"`
	Bytes     int64  `json:"bytes"`
	Truncated bool   `json:"truncated,omitempty"`
}

// ArtifactRef identifies a worker-uploaded immutable result object. The API
// validates the metadata and scope without loading the object body.
type ArtifactRef struct {
	ID     string `json:"id"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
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
	CompileFile  *ArtifactRef `json:"compile_file,omitempty"`
	Sandbox      string       `json:"sandbox,omitempty"`
	StartedAt    *time.Time   `json:"started_at,omitempty"`
	FinishedAt   *time.Time   `json:"finished_at,omitempty"`
	CaseResults  []CaseResult `json:"case_results"`
}

// fileTable indexes the job's files by id for reference validation.
func (j Job) fileTable() map[string]File {
	table := make(map[string]File, len(j.Files))
	for _, file := range j.Files {
		table[file.ID] = file
	}
	return table
}

func validFileRef(table map[string]File, ref *FileRef, kind, name string) error {
	if ref == nil {
		return nil
	}
	file, ok := table[ref.FileID]
	if !ok {
		return fmt.Errorf("%s references file %q outside the file table", name, ref.FileID)
	}
	if file.Kind != kind {
		return fmt.Errorf("%s must reference a %s file (got kind=%s)", name, kind, file.Kind)
	}
	return nil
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
	if j.Attempt < 1 {
		return errors.New("attempt must be positive")
	}
	if j.RunOnly {
		if j.ProblemType != "traditional" || len(j.Tests) != 1 || j.Tests[0].Answer != "" {
			return errors.New("run_only is only valid for one traditional test without an answer")
		}
	}
	if !ProblemTypes[j.ProblemType] {
		return fmt.Errorf("problem_type %q is not one of traditional/interactive/communication/output_only", j.ProblemType)
	}
	if j.ProblemType != "output_only" && !WireLanguages[j.Language] {
		return fmt.Errorf("language %q is not in the worker language table (go/cpp/c/python)", j.Language)
	}
	if j.LanguageOptions != "" && len(j.LanguageOptions) > 256 {
		return errors.New("language_options must be at most 256 characters")
	}
	if _, err := uuid.Parse(j.SubmissionID); err != nil {
		return errors.New("submission_id must be a uuid")
	}
	if j.Storage.Kind != "minio" || j.Storage.Endpoint == "" || j.Storage.Bucket == "" {
		return errors.New("storage must point at a minio endpoint and bucket")
	}
	if strings.ContainsAny(j.Storage.Endpoint+j.Storage.Bucket, " \t\r\n") {
		return errors.New("storage endpoint and bucket must not contain whitespace")
	}
	if len(j.Files) == 0 {
		return errors.New("the file table must not be empty")
	}
	table := j.fileTable()
	for i, file := range j.Files {
		if _, err := uuid.Parse(file.ID); err != nil {
			return fmt.Errorf("files[%d].id must be a uuid", i)
		}
		if !FileKinds[file.Kind] {
			return fmt.Errorf("files[%d].kind %q is unknown", i, file.Kind)
		}
		if file.ObjectKey != file.ID {
			return fmt.Errorf("files[%d].object_key is invalid", i)
		}
		if !sha256Pattern.MatchString(file.SHA256) {
			return fmt.Errorf("files[%d].sha256 must be 64 lowercase hex characters", i)
		}
		if file.Bytes < 0 {
			return fmt.Errorf("files[%d].bytes must be non-negative", i)
		}
		if _, duplicate := table[file.ID]; duplicate && table[file.ID] != file {
			return fmt.Errorf("files[%d].id is duplicated with conflicting metadata", i)
		}
	}
	if err := j.validateSources(table); err != nil {
		return err
	}
	if len(j.Tests) == 0 {
		return errors.New("at least one test is required")
	}
	seenCases := make(map[string]struct{}, len(j.Tests))
	for i, test := range j.Tests {
		if j.ProblemType == "output_only" {
			if test.Submission != "" {
				if err := validFileRef(table, &FileRef{FileID: test.Submission}, "source", "test submission"); err != nil {
					return err
				}
			}
		} else if test.Submission != "" {
			return errors.New("submission file references are only valid for output-only problems")
		}
		if !safeIDPattern.MatchString(test.CaseID) {
			return fmt.Errorf("tests[%d].case_id is invalid", i)
		}
		if _, duplicate := seenCases[test.CaseID]; duplicate {
			return fmt.Errorf("tests[%d].case_id is duplicated", i)
		}
		seenCases[test.CaseID] = struct{}{}
		if test.Input != "" {
			if err := validFileRef(table, &FileRef{FileID: test.Input}, "input", fmt.Sprintf("tests[%d].input", i)); err != nil {
				return err
			}
		}
		if test.Answer != "" {
			if err := validFileRef(table, &FileRef{FileID: test.Answer}, "answer", fmt.Sprintf("tests[%d].answer", i)); err != nil {
				return err
			}
		}
	}
	if err := j.validateConfig(table); err != nil {
		return err
	}
	if j.Limits.CPUMs < 1 || j.Limits.WallMs < 1 || j.Limits.MemoryBytes < 1 ||
		j.Limits.OutputBytes < 1 || j.Limits.Processes < 1 {
		return errors.New("limits must be positive")
	}
	return nil
}

func (j Job) validateSources(table map[string]File) error {
	if j.ProblemType == "output_only" {
		if len(j.Sources) != 0 {
			return errors.New("output-only submissions use per-test submission files, not program sources")
		}
		return nil
	}
	if len(j.Sources) == 0 {
		return errors.New("at least one source is required")
	}
	roles := map[string]bool{}
	for i, source := range j.Sources {
		if source.Role != SourceRoleMain && source.Role != SourceRolePartner {
			return fmt.Errorf("sources[%d].role must be main or partner", i)
		}
		if roles[source.Role] {
			return fmt.Errorf("sources[%d].role %q is duplicated", i, source.Role)
		}
		roles[source.Role] = true
		if source.PrependFileID != "" {
			if err := validFileRef(table, &FileRef{FileID: source.PrependFileID}, FileWrap, fmt.Sprintf("sources[%d].prepend", i)); err != nil {
				return err
			}
		}
		if source.AppendFileID != "" {
			if err := validFileRef(table, &FileRef{FileID: source.AppendFileID}, FileWrap, fmt.Sprintf("sources[%d].append", i)); err != nil {
				return err
			}
		}
		if err := validFileRef(table, &FileRef{FileID: source.FileID}, "source", fmt.Sprintf("sources[%d]", i)); err != nil {
			return err
		}
	}
	if !roles[SourceRoleMain] {
		return errors.New("a main source is required")
	}
	dual := j.Config.Communication != nil && j.Config.Communication.Mode == "dual_source"
	if dual != roles[SourceRolePartner] {
		if dual {
			return errors.New("communication mode=dual_source requires a partner source")
		}
		return errors.New("partner sources are only valid for communication mode=dual_source")
	}
	return nil
}

func (j Job) validateConfig(table map[string]File) error {
	if j.Config.Checker != nil {
		switch j.Config.Checker.Kind {
		case "default", "token":
			if j.Config.Checker.Source != nil {
				return errors.New("checker.source is only valid with kind=testlib")
			}
		case "testlib":
			if j.Config.Checker.Source == nil {
				return errors.New("checker kind=testlib requires checker.source")
			}
			if err := validFileRef(table, j.Config.Checker.Source, "checker", "checker.source"); err != nil {
				return err
			}
		default:
			return errors.New("checker.kind must be default, token or testlib")
		}
	}
	if j.Config.Interactor != nil {
		if err := validFileRef(table, j.Config.Interactor, "interactor", "config.interactor"); err != nil {
			return err
		}
	}
	switch j.ProblemType {
	case "interactive":
		if j.Config.Interactor == nil {
			return errors.New("interactive problems require config.interactor")
		}
		if j.Config.Communication != nil {
			return errors.New("config.communication is only valid for communication problems")
		}
	case "communication":
		if j.Config.Interactor == nil {
			return errors.New("communication problems require config.interactor")
		}
		if j.Config.Communication == nil {
			return errors.New("communication problems require config.communication")
		}
		switch j.Config.Communication.Mode {
		case "single_source":
			if err := validFileRef(table, j.Config.Communication.Harness, "harness", "config.communication.harness"); err != nil {
				return err
			}
		case "dual_source", "shared_source":
			if j.Config.Communication.Harness != nil {
				return errors.New("communication harness is only valid with mode=single_source")
			}
		default:
			return errors.New("communication.mode must be single_source, dual_source or shared_source")
		}
	default:
		if j.Config.Interactor != nil || j.Config.Communication != nil {
			return errors.New("interactor and communication are only valid for interactive/communication problems")
		}
	}
	seenHeaders := map[string]struct{}{}
	for i, header := range j.Config.Headers {
		if !headerNamePattern.MatchString(header.Name) {
			return fmt.Errorf("config.headers[%d].name is invalid", i)
		}
		if _, duplicate := seenHeaders[header.Name]; duplicate {
			return fmt.Errorf("config.headers[%d].name is duplicated", i)
		}
		seenHeaders[header.Name] = struct{}{}
		if err := validFileRef(table, &FileRef{FileID: header.FileID}, "header", fmt.Sprintf("config.headers[%d]", i)); err != nil {
			return err
		}
	}
	if j.Config.Wrap != nil {
		if j.Config.Wrap.Prepend == nil && j.Config.Wrap.Append == nil {
			return errors.New("config.wrap requires prepend, append or both")
		}
		if err := validFileRef(table, j.Config.Wrap.Prepend, "wrap", "config.wrap.prepend"); err != nil {
			return err
		}
		if err := validFileRef(table, j.Config.Wrap.Append, "wrap", "config.wrap.append"); err != nil {
			return err
		}
	}
	return nil
}

func (j Job) idempotencyKey() string { return fmt.Sprintf("%s:%d", j.JobID, j.Attempt) }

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
	wantVersion := SchemaVersion
	if messageType == MessageTypeJobResult {
		wantVersion = ResultSchemaVersion
	}
	if version != wantVersion || kind != messageType {
		return fmt.Errorf("unsupported judge stream headers (want schema_version=%s message_type=%s)", wantVersion, messageType)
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

// jobXAddValues builds the exact XADD field set for one judge.job: the
// three stream fields are the envelope and the payload is the Job object
// itself — never a nested envelope.
func jobXAddValues(job Job) (map[string]any, error) {
	payload, err := json.Marshal(job)
	if err != nil {
		return nil, err
	}
	// Self-check: the payload must survive the worker's strict parser.
	var roundTrip Job
	if err := decodeStrict(string(payload), &roundTrip); err != nil {
		return nil, fmt.Errorf("job payload is not protocol-clean: %w", err)
	}
	return map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJob, "payload": string(payload),
	}, nil
}

// PublishJob admits one judge.job payload to the ranked ready queue.
func PublishJob(ctx context.Context, client *redis.Client, stream string, job Job) (string, error) {
	if client == nil {
		return "", errors.New("redis client is not configured")
	}
	if err := job.Validate(); err != nil {
		return "", err
	}
	if err := admitReadyJobs(ctx, client, stream, []Job{job}); err != nil {
		return "", err
	}
	return "0-0", nil
}

// PublishJobs pipelines complete submission batches in one Redis round trip.
// Validate every payload before sending any of them.
func PublishJobs(ctx context.Context, client *redis.Client, stream string, jobs []Job) error {
	if client == nil {
		return errors.New("redis client is not configured")
	}
	for _, job := range jobs {
		if err := job.Validate(); err != nil {
			return err
		}
	}
	return admitReadyJobs(ctx, client, stream, jobs)
}

// admitReadyJobs validates and admits complete jobs into the ranked ready queue
// in one Redis script. Per-job bounded receipts make publication replay safe
// even if a worker claims a ticket before the database publisher commits.
func admitReadyJobs(ctx context.Context, client *redis.Client, stream string, jobs []Job) error {
	if len(jobs) == 0 {
		return nil
	}
	keys := []string{stream + ":ready", stream + ":payloads", stream + ":sequence"}
	args := make([]any, 0, len(jobs)*3)
	for _, job := range jobs {
		payload, err := json.Marshal(job)
		if err != nil {
			return err
		}
		priority := job.Priority
		if priority < -100 || priority > 100 {
			return ErrInvalidSubmission
		}
		keys = append(keys, stream+":admitted:"+job.JobID)
		args = append(args, job.JobID, priority, string(payload))
	}
	script := redis.NewScript(`
local ready, payloads, seq = KEYS[1], KEYS[2], KEYS[3]
for i=1,#ARGV,3 do
  local id=ARGV[i]
  local receipt=KEYS[3+((i+2)/3)]
  if redis.call('EXISTS',receipt)==0 then
    if not redis.call('ZSCORE',ready,id) then
      local sequence=redis.call('INCR', seq)
      local score=(100-tonumber(ARGV[i+1]))*100000000000+sequence
      redis.call('HSET', payloads, id, ARGV[i+2])
      redis.call('ZADD', ready, score, id)
    end
    redis.call('SET',receipt,'1','NX','EX',86400)
  end
end
return 1`)
	return script.Run(ctx, client, keys, args...).Err()
}

// SetReadyJudgeJobPriority changes the rank of an existing waiting ticket while
// preserving its UUID and payload. Leased or unknown jobs are not active-ready.
func SetReadyJudgeJobPriority(ctx context.Context, client *redis.Client, stream string, jobID uuid.UUID, priority int) error {
	if client == nil || jobID == uuid.Nil || priority < -100 || priority > 100 {
		return ErrInvalidSubmission
	}
	script := redis.NewScript(`
local score=redis.call('ZSCORE',KEYS[1],ARGV[1])
if not score then return 0 end
local sequence=tonumber(score)%100000000000
redis.call('ZADD',KEYS[1],(100-tonumber(ARGV[2]))*100000000000+sequence,ARGV[1])
return 1`)
	n, err := script.Run(ctx, client, []string{stream + ":ready", stream + ":sequence"}, jobID.String(), priority).Int()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrJudgeJobNotActive
	}
	return nil
}

// RemoveReadyJudgeJobs removes only unclaimed tickets. Call after the durable
// cancellation transaction commits; active stream entries remain untouched.
func RemoveReadyJudgeJobs(ctx context.Context, client *redis.Client, stream string, ids []uuid.UUID) error {
	if client == nil {
		return errors.New("redis client is not configured")
	}
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id.String()
	}
	script := redis.NewScript(`
for i=1,#ARGV do
  if redis.call('ZREM',KEYS[1],ARGV[i])==1 then redis.call('HDEL',KEYS[2],ARGV[i]) end
end
return 1`)
	return script.Run(ctx, client, []string{stream + ":ready", stream + ":payloads"}, args...).Err()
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
		"schema_version": ResultSchemaVersion, "message_type": MessageTypeJobResult, "payload": string(payload),
	}}).Result()
}
