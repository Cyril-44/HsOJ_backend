package judge

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPublishJobsValidatesWholeBatchAndIncludesEverySubtask(t *testing.T) {
	client := isolatedRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first, second := baseJob(), baseJob()
	second.JobID = "job-2"
	for _, job := range []*Job{&first, &second} {
		job.Tests[0].Group, job.Tests[0].Scoring = 1, "min"
		other := job.Tests[0]
		other.CaseID, other.Group, other.Scoring, other.DependsOn = "dependent", 2, "sum", []int{1}
		job.Tests = append(job.Tests, other)
	}
	invalid := second
	invalid.JobID = "../invalid"
	if err := PublishJobs(ctx, client, "jobs", []Job{first, invalid}); err == nil {
		t.Fatal("invalid batch was published")
	}
	if count, err := client.ZCard(ctx, "jobs:ready").Result(); err != nil || count != 0 {
		t.Fatal("batch validation left partially published submissions")
	}
	if err := PublishJobs(ctx, client, "jobs", []Job{first, second}); err != nil {
		t.Fatal(err)
	}
	ids, err := client.ZRange(ctx, "jobs:ready", 0, -1).Result()
	if err != nil || len(ids) != 2 {
		t.Fatalf("ready jobs=%d err=%v", len(ids), err)
	}
	for i, id := range ids {
		payload, err := client.HGet(ctx, "jobs:payloads", id).Result()
		if err != nil {
			t.Fatal(err)
		}
		var restored Job
		if err := json.Unmarshal([]byte(payload), &restored); err != nil {
			t.Fatal(err)
		}
		if restored.JobID != []string{first.JobID, second.JobID}[i] || len(restored.Tests) != 2 || restored.Tests[1].Group != 2 || len(restored.Tests[1].DependsOn) != 1 || restored.Tests[1].DependsOn[0] != 1 {
			t.Fatal("batch omitted or deferred a subtask")
		}
	}
}

func TestReadyPriorityUpdatePreservesTicketAndReplays(t *testing.T) {
	client := isolatedRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job := baseJob()
	job.JobID = uuid.NewString()
	job.Priority = -10
	if err := PublishJobs(ctx, client, "ranked", []Job{job}); err != nil {
		t.Fatal(err)
	}
	if err := PublishJobs(ctx, client, "ranked", []Job{job}); err != nil {
		t.Fatal(err)
	}
	if n, err := client.ZCard(ctx, "ranked:ready").Result(); err != nil || n != 1 {
		t.Fatalf("duplicate admission count=%d err=%v", n, err)
	}
	before, err := client.ZScore(ctx, "ranked:ready", job.JobID).Result()
	if err != nil {
		t.Fatal(err)
	}
	id, err := uuid.Parse(job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetReadyJudgeJobPriority(ctx, client, "ranked", id, 50); err != nil {
		t.Fatal(err)
	}
	after, err := client.ZScore(ctx, "ranked:ready", job.JobID).Result()
	if err != nil || after >= before {
		t.Fatalf("priority did not move ahead: before=%v after=%v err=%v", before, after, err)
	}
	if err := SetReadyJudgeJobPriority(ctx, client, "ranked", id, 50); err != nil {
		t.Fatal(err)
	}
	unchanged, _ := client.ZScore(ctx, "ranked:ready", job.JobID).Result()
	if unchanged != after {
		t.Fatalf("same-priority update reordered ticket: %v -> %v", after, unchanged)
	}
	if err := RemoveReadyJudgeJobs(ctx, client, "ranked", []uuid.UUID{id}); err != nil {
		t.Fatal(err)
	}
	if err := SetReadyJudgeJobPriority(ctx, client, "ranked", id, 25); !errors.Is(err, ErrJudgeJobNotActive) {
		t.Fatalf("leased/removed ticket update err=%v", err)
	}
}
