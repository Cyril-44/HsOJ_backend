package judge

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func validRef(id string) ObjectRef {
	sum := sha256.Sum256([]byte(id))
	return ObjectRef{UUID: id, DownloadURL: "https://minio.example.test/" + id, SHA256: hex.EncodeToString(sum[:]), SizeBytes: 10}
}

func validJob() Job {
	return Job{
		SchemaVersion: SchemaVersion, MessageType: "judge.job", JobID: "job-1", RunID: "run-1", Attempt: 1, Language: "go",
		Source: validRef("source"), TestCases: []TestCase{{UUID: "case-1", CaseNo: 1, Input: validRef("input"), Expected: validRef("expected")}},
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
