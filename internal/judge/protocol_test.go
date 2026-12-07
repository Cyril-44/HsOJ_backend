package judge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// fileEntry builds one file-table entry whose integrity metadata matches
// content, as the materializer would produce it.
func fileEntry(id, kind, content string) File {
	return File{ID: id, Kind: kind, ObjectKey: id, SHA256: digest(content), Bytes: int64(len(content))}
}

func ref(id string) *FileRef { return &FileRef{FileID: id} }

var (
	sourceID = "67b67d18-0000-4000-8000-000000000001"
	inputID  = "67b67d18-0000-4000-8000-000000000002"
	answerID = "67b67d18-0000-4000-8000-000000000003"
)

func baseFiles() []File {
	return []File{
		fileEntry(sourceID, "source", "print(2)"),
		fileEntry(inputID, "input", "1"),
		fileEntry(answerID, "answer", "2\n"),
	}
}

func baseJob() Job {
	return Job{
		JobID: "job-1", SubmissionID: sourceID,
		RunID: uuid.NewString(), Attempt: 1, ProblemID: uuid.NewString(),
		ProblemType: "traditional", Language: "python",
		Sources: []Source{{Role: SourceRoleMain, FileID: sourceID}},
		Tests:   []Test{{CaseID: uuid.NewString(), Input: inputID, Answer: answerID}},
		Limits:  Limits{CPUMs: 1000, WallMs: 2000, MemoryBytes: 268435456, OutputBytes: 67108864, Processes: 64},
		Config:  JobConfig{Checker: &CheckerConfig{Kind: "token"}},
		Files:   baseFiles(),
		Storage: StorageEndpoint{Kind: "minio", Endpoint: "192.168.0.107:9000", Bucket: "hsoj-files"},
	}
}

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
	job := baseJob()
	values := jobValues(t, job)

	// The payload must be the Job object itself — no nested envelope.
	var raw map[string]any
	if err := json.Unmarshal([]byte(values["payload"].(string)), &raw); err != nil {
		t.Fatal(err)
	}
	if _, nested := raw["schema_version"]; nested {
		t.Fatal("payload must not nest schema_version (worker rejects unknown fields)")
	}
	// Exact v3 key set — additions or leftovers both break the strict worker.
	wantKeys := []string{
		"job_id", "submission_id", "run_id", "attempt", "problem_id",
		"problem_type", "language", "sources", "tests", "limits", "config", "files", "storage",
	}
	if len(raw) != len(wantKeys) {
		t.Fatalf("payload key set drift: %v", raw)
	}
	for _, key := range wantKeys {
		if _, ok := raw[key]; !ok {
			t.Fatalf("payload missing key %q: %v", key, raw)
		}
	}
	// No v2 leftovers: the transfer block, per-asset refs and revision_no
	// (API-internal submission versioning) are gone.
	for _, forbidden := range []string{"transfer", "source", "revision_no"} {
		if _, exists := raw[forbidden]; exists {
			t.Fatalf("payload still carries v2 key %q", forbidden)
		}
	}
	files := raw["files"].([]any)
	entry := files[0].(map[string]any)
	for _, key := range []string{"id", "kind", "object_key", "sha256", "bytes"} {
		if _, exists := entry[key]; !exists {
			t.Fatalf("file entry missing %q: %v", key, entry)
		}
	}

	decoded, err := DecodeJob(values)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.idempotencyKey() != "job-1:1" {
		t.Fatalf("unexpected idempotency key: %s", decoded.idempotencyKey())
	}
}

// TestAllProblemTypesRoundTrip covers the v3 contracts for all four problem
// types, including both communication layouts.
func TestAllProblemTypesRoundTrip(t *testing.T) {
	newID := func() string { return uuid.NewString() }
	traditional := baseJob()

	interactive := baseJob()
	interactorID := newID()
	interactive.ProblemType = "interactive"
	interactive.Config = JobConfig{Interactor: ref(interactorID)}
	interactive.Files = append(baseFiles(), fileEntry(interactorID, "interactor", "#include \"testlib.h\"\nint main(){}"))
	interactive.Tests = []Test{{CaseID: newID()}} // feed/answer optional

	dualCommunication := baseJob()
	partnerID, commInteractorID := newID(), newID()
	dualCommunication.ProblemType = "communication"
	dualCommunication.Sources = append(dualCommunication.Sources, Source{Role: SourceRolePartner, FileID: partnerID})
	dualCommunication.Config = JobConfig{
		Interactor:    ref(commInteractorID),
		Communication: &CommunicationConfig{Mode: "dual_source"},
	}
	dualCommunication.Files = append(baseFiles(),
		fileEntry(partnerID, "source", "int main(){}"),
		fileEntry(commInteractorID, "interactor", "#include \"testlib.h\"\nint main(){}"),
	)

	singleCommunication := baseJob()
	harnessID, singleInteractorID, headerID, wrapID := newID(), newID(), newID(), newID()
	singleCommunication.ProblemType = "communication"
	singleCommunication.Config = JobConfig{
		Interactor:    ref(singleInteractorID),
		Communication: &CommunicationConfig{Mode: "single_source", Harness: ref(harnessID)},
		Headers:       []HeaderFile{{Name: "lib.h", FileID: headerID}},
		Wrap:          &WrapConfig{Prepend: ref(wrapID)},
	}
	singleCommunication.Files = append(baseFiles(),
		fileEntry(singleInteractorID, "interactor", "#include \"testlib.h\"\nint main(){}"),
		fileEntry(harnessID, "harness", "#include \"lib.h\"\nint main(){}"),
		fileEntry(headerID, "header", "#pragma once\n"),
		fileEntry(wrapID, "wrap", "signed main(){\n"),
	)

	outputOnly := baseJob()
	outputOnly.ProblemType = "output_only"
	outputOnly.Config = JobConfig{Checker: &CheckerConfig{Kind: "testlib", Source: ref(answerID)}}
	// Reusing the answer file as checker source is a kind conflict; give it
	// its own checker file instead.
	checkerID := newID()
	outputOnly.Config = JobConfig{Checker: &CheckerConfig{Kind: "testlib", Source: ref(checkerID)}}
	outputOnly.Files = append(baseFiles(), fileEntry(checkerID, "checker", "#include \"testlib.h\"\nint main(){}"))
	outputOnly.Sources = []Source{}
	outputOnly.Tests = []Test{{CaseID: newID(), Answer: answerID, Submission: sourceID}}

	for name, job := range map[string]Job{
		"traditional":                      traditional,
		"interactive":                      interactive,
		"communication dual":               dualCommunication,
		"communication single":             singleCommunication,
		"output_only with testlib checker": outputOnly,
	} {
		if err := job.Validate(); err != nil {
			t.Fatalf("%s: expected valid: %v", name, err)
		}
		decoded, err := DecodeJob(jobValues(t, job))
		if err != nil {
			t.Fatalf("%s: round trip: %v", name, err)
		}
		if decoded.ProblemType != job.ProblemType || len(decoded.Files) != len(job.Files) {
			t.Fatalf("%s: round trip lost content: %+v", name, decoded)
		}
	}
}

func TestJobValidationRejectsProtocolViolations(t *testing.T) {
	newID := func() string { return uuid.NewString() }
	cases := []struct {
		name string
		mut  func(*Job)
	}{
		{"v1 language slug", func(j *Job) { j.Language = "python3" }},
		{"unknown language", func(j *Job) { j.Language = "rust" }},
		{"unknown problem type", func(j *Job) { j.ProblemType = "submittive" }},
		{"non-uuid submission id", func(j *Job) { j.SubmissionID = "job-submission-1" }},
		{"unsafe id characters", func(j *Job) { j.ProblemID = "问题/1001" }},
		{"zero attempt", func(j *Job) { j.Attempt = 0 }},
		{"empty file table", func(j *Job) { j.Files = nil }},
		{"non-uuid file id", func(j *Job) { j.Files[0].ID = "not-a-uuid" }},
		{"unknown file kind", func(j *Job) { j.Files[0].Kind = "payload" }},
		{"uppercase sha256", func(j *Job) { j.Files[0].SHA256 = strings.ToUpper(j.Files[0].SHA256) }},
		{"escaping object key", func(j *Job) { j.Files[0].ObjectKey = "../escape" }},
		{"missing storage endpoint", func(j *Job) { j.Storage.Endpoint = "" }},
		{"missing storage bucket", func(j *Job) { j.Storage.Bucket = "" }},
		{"non-minio storage", func(j *Job) { j.Storage.Kind = "s3" }},
		{"no sources", func(j *Job) { j.Sources = nil }},
		{"partner on non-communication", func(j *Job) {
			partner := uuid.NewString()
			j.Sources = append(j.Sources, Source{Role: SourceRolePartner, FileID: partner})
			j.Files = append(j.Files, fileEntry(partner, "source", "int main(){}"))
		}},
		{"source outside file table", func(j *Job) { j.Sources[0].FileID = uuid.NewString() }},
		{"duplicate case id", func(j *Job) { j.Tests = append(j.Tests, j.Tests[0]) }},
		{"test input of wrong kind", func(j *Job) { j.Tests[0].Input = sourceID }},
		{"bad checker kind", func(j *Job) { j.Config.Checker.Kind = "float" }},
		{"checker source on token kind", func(j *Job) { j.Config.Checker.Source = ref(sourceID) }},
		{"missing checker source on testlib", func(j *Job) { j.Config.Checker = &CheckerConfig{Kind: "testlib"} }},
		{"checker source of wrong kind", func(j *Job) {
			j.Config.Checker = &CheckerConfig{Kind: "testlib", Source: ref(inputID)}
		}},
		{"interactive without interactor", func(j *Job) { j.ProblemType = "interactive"; j.Config = JobConfig{} }},
		{"interactor on traditional", func(j *Job) {
			id := uuid.NewString()
			j.Config.Interactor = ref(id)
			j.Files = append(j.Files, fileEntry(id, "interactor", "x"))
		}},
		{"communication without mode", func(j *Job) {
			j.ProblemType = "communication"
			id := uuid.NewString()
			j.Config = JobConfig{Interactor: ref(id)}
			j.Files = append(j.Files, fileEntry(id, "interactor", "x"))
		}},
		{"dual communication without partner source", func(j *Job) {
			j.ProblemType = "communication"
			id := uuid.NewString()
			j.Config = JobConfig{Interactor: ref(id), Communication: &CommunicationConfig{Mode: "dual_source"}}
			j.Files = append(j.Files, fileEntry(id, "interactor", "x"))
		}},

		{"header with path in name", func(j *Job) {
			id := newID()
			j.Config.Headers = []HeaderFile{{Name: "../evil.h", FileID: id}}
			j.Files = append(j.Files, fileEntry(id, "header", "x"))
		}},
		{"wrap without parts", func(j *Job) { j.Config.Wrap = &WrapConfig{} }},
		{"non-positive limits", func(j *Job) { j.Limits.MemoryBytes = 0 }},
	}
	for _, tc := range cases {
		job := baseJob()
		tc.mut(&job)
		if err := job.Validate(); err == nil {
			t.Fatalf("%s: expected rejection", tc.name)
		}
	}
}

func TestDecodeJobRejectsUnknownFieldsAndBadHeaders(t *testing.T) {
	job := baseJob()
	values := jobValues(t, job)

	// Unknown fields inside the payload are rejected, mirroring the worker.
	payload, _ := values["payload"].(string)
	var annotated map[string]any
	if err := json.Unmarshal([]byte(payload), &annotated); err != nil {
		t.Fatal(err)
	}
	annotated["transfer"] = map[string]any{"root_path": "/tmp/problem/x"}
	strict, _ := json.Marshal(annotated)
	if _, err := DecodeJob(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJob, "payload": string(strict),
	}); err == nil {
		t.Fatal("unknown payload field must be rejected")
	}

	// Wrong XADD headers are rejected before the payload is parsed.
	if _, err := DecodeJob(map[string]any{"schema_version": "2", "message_type": MessageTypeJob, "payload": payload}); err == nil {
		t.Fatal("wrong schema_version must be rejected")
	}
	if _, err := DecodeJob(map[string]any{"schema_version": SchemaVersion, "message_type": "judge.other", "payload": payload}); err == nil {
		t.Fatal("wrong message_type must be rejected")
	}
}

func TestResultMessageDecode(t *testing.T) {
	result := JobResult{JobID: "job-1", RunID: "run-1", Attempt: 1, Verdict: "accepted"}
	payload, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeResult(map[string]any{
		"schema_version": ResultSchemaVersion, "message_type": MessageTypeJobResult, "payload": string(payload),
	})
	if err != nil || decoded.JobID != result.JobID {
		t.Fatalf("result decode: %#v %v", decoded, err)
	}
	if _, err := DecodeResult(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJob, "payload": string(payload),
	}); err == nil {
		t.Fatal("result decode must require judge.job_result headers")
	}
	if _, err := DecodeResult(map[string]any{
		"schema_version": SchemaVersion, "message_type": MessageTypeJobResult, "payload": string(payload),
	}); err == nil {
		t.Fatal("v3 terminal results must be rejected; artifact refs require schema v4")
	}
}

// TestResultDecodeToleratesWorkerExtensions reproduces the production
// incident: the external worker echoes submission_id (and may add more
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
		"schema_version": ResultSchemaVersion, "message_type": MessageTypeJobResult, "payload": payload,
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
		"schema_version": ResultSchemaVersion, "message_type": MessageTypeJobResult, "payload": "{not-json",
	}); err == nil {
		t.Fatal("malformed JSON must still fail")
	}
	if _, err := DecodeResult(map[string]any{
		"schema_version": ResultSchemaVersion, "message_type": MessageTypeJobResult,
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
		"schema_version": ResultSchemaVersion, "message_type": MessageTypeJobResult, "payload": payload,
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

func TestRunOnlyJobValidation(t *testing.T) {
	job := baseJob()
	job.Tests[0].Answer = ""
	job.RunOnly = true
	job.Config.Checker = nil
	if err := job.Validate(); err != nil {
		t.Fatalf("valid run-only job rejected: %v", err)
	}

	invalid := job
	invalid.ProblemType = "interactive"
	if err := invalid.Validate(); err == nil {
		t.Fatal("run-only interactive job was accepted")
	}
	invalid = job
	invalid.Tests = append(invalid.Tests, Test{CaseID: uuid.NewString()})
	if err := invalid.Validate(); err == nil {
		t.Fatal("multi-test run-only job was accepted")
	}
	invalid = job
	invalid.Tests[0].Answer = answerID
	if err := invalid.Validate(); err == nil {
		t.Fatal("run-only job with an answer was accepted")
	}
}
