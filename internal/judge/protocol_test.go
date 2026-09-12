package judge

import (
	"crypto/sha256"

	"encoding/hex"
	"encoding/json"
	"github.com/google/uuid"
	"strings"
	"testing"
)

func digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func validAsset(path, content string) AssetRef {
	return AssetRef{TransferKind: "temp_file", Path: path, SHA256: digest(content), SizeBytes: int64(len(content))}
}

func validJob() Job {
	return Job{
		JobID: "job-1", SubmissionID: "67b67d18-0000-4000-8000-000000000001", RevisionNo: 1,
		RunID: "run-1", Attempt: 1, ProblemID: "1001", ProblemType: "traditional", Language: "python",
		Source: validAsset("source.txt", "print(2)"),
		Tests: []Test{{
			CaseID: "case-1", Checker: TokenChecker(),
			Input:          refPtr(validAsset("cases/case-1/input.txt", "1")),
			ExpectedOutput: refPtr(validAsset("cases/case-1/expected.txt", "2\n")),
		}},
		Limits:   Limits{CPUMs: 1000, WallMs: 2000, MemoryBytes: 268435456, OutputBytes: 67108864, Processes: 64},
		Transfer: &TransferConfig{Kind: "temp_directory", RootPath: "/tmp/problem/67b67d18-0000-4000-8000-000000000001/1"},
	}
}

func refPtr(ref AssetRef) *AssetRef { return &ref }

// jobValues builds the XADD field map exactly as the publisher writes it.
func jobValues(t *testing.T, job Job) map[string]any {
	t.Helper()
	payload, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJob, "payload": string(payload),
	}
}

func TestJobWireFormatIsProtocolClean(t *testing.T) {
	job := validJob()
	values := jobValues(t, job)

	// The payload must be the Job object itself — no nested envelope.
	var raw map[string]any
	if err := json.Unmarshal([]byte(values["payload"].(string)), &raw); err != nil {
		t.Fatal(err)
	}
	if _, nested := raw["schema_version"]; nested {
		t.Fatal("payload must not nest schema_version (worker rejects unknown fields)")
	}
	if _, nested := raw["message_type"]; nested {
		t.Fatal("payload must not nest message_type")
	}
	// Exact v2 key set — additions or leftovers both break the strict worker.
	wantKeys := []string{
		"job_id", "submission_id", "revision_no", "run_id", "attempt", "problem_id",
		"problem_type", "language", "source", "tests", "limits", "transfer",
	}
	if len(raw) != len(wantKeys) {
		t.Fatalf("payload key set drift: %v", raw)
	}
	for _, key := range wantKeys {
		if _, ok := raw[key]; !ok {
			t.Fatalf("payload missing key %q: %v", key, raw)
		}
	}
	// Field mapping spot checks from the protocol examples.
	limits := raw["limits"].(map[string]any)
	for _, forbidden := range []string{"time_limit_ms", "wall_time_limit_ms", "memory_limit_kb", "output_limit_bytes", "max_processes", "max_parallel_cases", "network_disabled"} {
		if _, exists := limits[forbidden]; exists {
			t.Fatalf("limits still carries v1 field %q", forbidden)
		}
	}
	tests := raw["tests"].([]any)
	first := tests[0].(map[string]any)
	for _, forbidden := range []string{"uuid", "case_no", "case_type"} {
		if _, exists := first[forbidden]; exists {
			t.Fatalf("test entry still carries v1 field %q", forbidden)
		}
	}
	if first["checker"].(map[string]any)["kind"] != "token" {
		t.Fatalf("expected the uniform token checker: %v", first["checker"])
	}
	source := raw["source"].(map[string]any)
	if _, exists := source["uuid"]; exists {
		t.Fatal("source must not carry uuid in v2")
	}
	transfer := raw["transfer"].(map[string]any)
	if _, exists := transfer["config"]; exists {
		t.Fatal("transfer must not carry config in v2")
	}
	if transfer["root_path"] != "/tmp/problem/"+job.SubmissionID+"/1" {
		t.Fatalf("root_path must mirror submission_id/revision_no: %v", transfer["root_path"])
	}

	decoded, err := DecodeJob(values)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.IdempotencyKey() != "job-1:1" {
		t.Fatalf("unexpected idempotency key: %s", decoded.IdempotencyKey())
	}
}

func TestJobValidationRejectsProtocolViolations(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Job)
	}{
		{"v1 language slug", func(j *Job) { j.Language = "python3" }},
		{"unknown language", func(j *Job) { j.Language = "rust" }},
		{"missing submission id", func(j *Job) { j.SubmissionID = "" }},
		{"unsafe id characters", func(j *Job) { j.ProblemID = "问题/1001" }},
		{"zero revision", func(j *Job) { j.RevisionNo = 0 }},
		{"root path mismatch", func(j *Job) { j.Transfer.RootPath = "/tmp/problem/" + j.SubmissionID + "/2" }},
		{"uppercase sha256", func(j *Job) { j.Source.SHA256 = strings.ToUpper(j.Source.SHA256) }},
		{"escaping path", func(j *Job) { j.Source.Path = "../escape" }},
		{"duplicate case id", func(j *Job) {
			j.Tests = append(j.Tests, j.Tests[0])
		}},
		{"bad checker kind", func(j *Job) { j.Tests[0].Checker = &Checker{Kind: "float"} }},
		{"non-positive limits", func(j *Job) { j.Limits.MemoryBytes = 0 }},
		{"unsupported transfer kind", func(j *Job) { j.Transfer.Kind = "http_download" }},
	}
	for _, tc := range cases {
		job := validJob()
		tc.mut(&job)
		if err := job.Validate(); err == nil {
			t.Fatalf("%s: expected rejection", tc.name)
		}
	}
}

func TestDecodeJobRejectsUnknownFieldsAndBadHeaders(t *testing.T) {
	job := validJob()
	values := jobValues(t, job)

	// Unknown fields inside the payload are rejected, mirroring the worker.
	payload, _ := values["payload"].(string)
	var annotated map[string]any
	if err := json.Unmarshal([]byte(payload), &annotated); err != nil {
		t.Fatal(err)
	}
	annotated["execution_policy"] = map[string]any{"time_limit_ms": 1000}
	strict, _ := json.Marshal(annotated)
	if _, err := DecodeJob(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJob, "payload": string(strict),
	}); err == nil {
		t.Fatal("unknown payload field must be rejected")
	}

	// Wrong XADD headers are rejected before the payload is parsed.
	if _, err := DecodeJob(map[string]any{"schema_version": "1", "message_type": MessageTypeJob, "payload": payload}); err == nil {
		t.Fatal("wrong schema_version must be rejected")
	}
	if _, err := DecodeJob(map[string]any{"schema_version": SchemaVersion, "message_type": "judge.other", "payload": payload}); err == nil {
		t.Fatal("wrong message_type must be rejected")
	}

	// A v1-style nested envelope payload must fail the strict decode.
	nested, _ := json.Marshal(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJob, "payload": payload,
	})
	if _, err := DecodeJob(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJob, "payload": string(nested),
	}); err == nil {
		t.Fatal("nested v1 envelope must be rejected")
	}
}

func TestResultMessageDecode(t *testing.T) {
	result := JobResult{JobID: "job-1", RunID: "run-1", Attempt: 1, Verdict: "accepted"}
	payload, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeResult(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJobResult, "payload": string(payload),
	})
	if err != nil || decoded.JobID != result.JobID {
		t.Fatalf("result decode: %#v %v", decoded, err)
	}
	if _, err := DecodeResult(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJob, "payload": string(payload),
	}); err == nil {
		t.Fatal("result decode must require judge.job_result headers")
	}
}

// TestResultDecodeToleratesWorkerExtensions reproduces the production
// incident: the external v2 worker echoes submission_id (and may add more
// fields later).  Result decoding must stay tolerant or the consumer dies.
func TestResultDecodeToleratesWorkerExtensions(t *testing.T) {
	payload := `{"job_id":"877298e3-e26e-4253-80f7-8b7af8cef5d7",` +
		`"submission_id":"67b67d18-0000-4000-8000-00000000e2e1","revision_no":1,` +
		`"run_id":"5aade971-dd7c-4f5e-97d6-25bc35874fa3","attempt":1,` +
		`"verdict":"accepted","score":100,"case_count":1,"total_time_ms":28,` +
		`"peak_memory_kb":4096,"judge_hostname":"worker-7","future_field":{"x":1},` +
		`"case_results":[{"job_id":"877298e3-e26e-4253-80f7-8b7af8cef5d7",` +
		`"run_id":"5aade971-dd7c-4f5e-97d6-25bc35874fa3","case_id":"case-1","case_no":1,` +
		`"status":"done","verdict":"accepted","score":100,"sandbox":"isolate"}]}`
	result, err := DecodeResult(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJobResult, "payload": payload,
	})
	if err != nil {
		t.Fatalf("worker extension fields must not break result decoding: %v", err)
	}
	if result.SubmissionID != "67b67d18-0000-4000-8000-00000000e2e1" || result.RevisionNo != 1 {
		t.Fatalf("submission linkage not captured: %+v", result)
	}
	if result.Verdict != "accepted" || result.Score != 100 || len(result.CaseResults) != 1 {
		t.Fatalf("result content lost: %+v", result)
	}
	// Structurally broken payloads still fail loudly (and get dead-lettered).
	if _, err := DecodeResult(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJobResult, "payload": "{not-json",
	}); err == nil {
		t.Fatal("malformed JSON must still fail")
	}
	if _, err := DecodeResult(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJobResult,
		"payload": `{"job_id":"j","run_id":"r","attempt":0}`,
	}); err == nil {
		t.Fatal("invalid identity must still fail")
	}
}

// TestResultFromDeployedWorkerApplies replays the EXACT payload dumped from
// the production results stream (job 2a23f1d1…): the deployed worker omits
// per-case `status`, reports memory as `peak_memory_kb`, and adds
// output_bytes/started_at/finished_at/problem_id/sandbox.  Validation used
// to reject this shape as "invalid submission".
func TestResultFromDeployedWorkerApplies(t *testing.T) {
	payload := `{"job_id":"2a23f1d1-48a6-4c5b-bbf3-804056c73934",` +
		`"run_id":"4a719c29-d046-4603-abaf-2ecb2efc6a7b","attempt":1,` +
		`"submission_id":"da359696-2837-476a-96db-d813c53491f3",` +
		`"problem_id":"9e2d8d37-3b90-4949-a0c5-f44b8036118e",` +
		`"verdict":"accepted","score":100,"case_count":1,` +
		`"case_results":[{"job_id":"2a23f1d1-48a6-4c5b-bbf3-804056c73934",` +
		`"run_id":"4a719c29-d046-4603-abaf-2ecb2efc6a7b",` +
		`"case_id":"6a094026-07f7-495a-b7bd-702c2455d0da","case_no":1,` +
		`"verdict":"accepted","score":100,"time_ms":7,"peak_memory_kb":9736,` +
		`"output_bytes":2}],` +
		`"total_time_ms":7,"peak_memory_kb":9736,` +
		`"started_at":"2026-09-11T14:27:36.694967276Z",` +
		`"finished_at":"2026-09-11T14:27:36.710442996Z","sandbox":"isolate"}`
	result, err := DecodeResult(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJobResult, "payload": payload,
	})
	if err != nil {
		t.Fatalf("deployed payload must decode: %v", err)
	}
	if result.ProblemID != "9e2d8d37-3b90-4949-a0c5-f44b8036118e" || result.Sandbox == "" {
		t.Fatalf("top-level linkage lost: %+v", result)
	}
	if !validJobResult(result, []string{"6a094026-07f7-495a-b7bd-702c2455d0da"}) {
		t.Fatal("deployed-worker case shape (no status, peak_memory_kb) must validate")
	}
	service := &Service{}
	records := service.caseRecordsFromResultLocked(uuid.Nil, nil, result.CaseResults)
	if len(records) != 1 || records[0].Status != "done" || records[0].MemoryKB != 9736 {
		t.Fatalf("status/memory aliasing broken: %+v", records[0])
	}
}
