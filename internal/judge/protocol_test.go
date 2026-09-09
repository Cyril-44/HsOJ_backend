package judge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
)

func validRef(id string) ObjectRef {
	sum := sha256.Sum256([]byte(id))
	return ObjectRef{UUID: id, DownloadURL: "https://minio.example.test/" + id, SHA256: hex.EncodeToString(sum[:]), SizeBytes: 10}
}

func validJob() Job {
	return Job{
		SchemaVersion: SchemaVersion, MessageType: "judge.job", JobID: "job-1", RunID: "run-1", Attempt: 1, Language: "go",
		Source: validRef("source"), TestCases: []TestCase{{UUID: "case-1", CaseNo: 1, CaseType: "traditional", Input: validRef("input"), Expected: validRef("expected")}},
		Policy: ExecutionPolicy{TimeLimitMS: 1000, WallTimeLimitMS: 2000, MemoryLimitKB: 1024, OutputLimitBytes: 4096, MaxProcesses: 1, MaxParallelCases: 1, NetworkDisabled: true},
	}
}

func TestJobEnvelopeRoundTrip(t *testing.T) {
	job := validJob()
	raw, err := EncodeEnvelope("judge.job", job)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeJob(map[string]any{"payload": raw})
	if err != nil {
		t.Fatal(err)
	}
	if decoded.IdempotencyKey() != "job-1:1" {
		t.Fatalf("unexpected idempotency key: %s", decoded.IdempotencyKey())
	}
}

func TestJobRejectsCredentialsAndMissingMaterial(t *testing.T) {
	job := validJob()
	job.Source.DownloadURL = "https://user:secret@minio.example.test/source"
	if err := job.Validate(); err == nil {
		t.Fatal("expected credential-bearing URL to be rejected")
	}
	job = validJob()
	job.TestCases[0].Input.DownloadURL = ""
	if err := job.Validate(); err == nil {
		t.Fatal("expected missing download material to be rejected")
	}
}

func TestTemporaryTransferValidation(t *testing.T) {
	job := validJob()
	root := "/tmp/problem/submission/1"
	job.Transfer = &TransferConfig{Kind: "temp_directory", RootPath: root}
	job.Source = ObjectRef{
		UUID: "source", TransferKind: "temp_file", Path: "source.txt",
		SHA256: validRef("source").SHA256, SizeBytes: 10,
	}
	job.TestCases[0].Input = ObjectRef{
		UUID: "input", TransferKind: "temp_file", Path: "cases/1/input.txt",
		SHA256: validRef("input").SHA256, SizeBytes: 10,
	}
	job.TestCases[0].Expected = ObjectRef{
		UUID: "expected", TransferKind: "temp_file", Path: "cases/1/expected.txt",
		SHA256: validRef("expected").SHA256, SizeBytes: 10,
	}
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	job.Source.Path = "../escape"
	if err := job.Validate(); err == nil {
		t.Fatal("escaping temporary path accepted")
	}
	job.Source.Path = "/tmp/problem/source"
	if err := job.Validate(); err == nil {
		t.Fatal("absolute temporary object path accepted")
	}
}

func TestResultEnvelopeDecode(t *testing.T) {
	result := JobResult{JobID: "job-1", RunID: "run-1", Attempt: 1, Verdict: "accepted"}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeResult(Envelope{SchemaVersion: SchemaVersion, MessageType: "judge.job_result", Payload: string(raw)})
	if err != nil || decoded.JobID != result.JobID {
		t.Fatalf("result decode: %#v %v", decoded, err)
	}
}
