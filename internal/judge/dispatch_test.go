package judge

import (
	"context"
	"encoding/json"
	"testing"
	"time"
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
	if count, err := client.XLen(ctx, "jobs").Result(); err != nil || count != 0 {
		t.Fatal("batch validation left partially published submissions")
	}
	if err := PublishJobs(ctx, client, "jobs", []Job{first, second}); err != nil {
		t.Fatal(err)
	}
	messages, err := client.XRange(ctx, "jobs", "-", "+").Result()
	if err != nil || len(messages) != 2 {
		t.Fatalf("published messages=%d err=%v", len(messages), err)
	}
	for i, message := range messages {
		var restored Job
		if err := json.Unmarshal([]byte(message.Values["payload"].(string)), &restored); err != nil {
			t.Fatal(err)
		}
		if restored.JobID != []string{first.JobID, second.JobID}[i] || len(restored.Tests) != 2 || restored.Tests[1].Group != 2 || len(restored.Tests[1].DependsOn) != 1 || restored.Tests[1].DependsOn[0] != 1 {
			t.Fatal("batch omitted or deferred a subtask")
		}
	}
}
