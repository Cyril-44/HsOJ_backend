package judge

import (
	"testing"
	"time"
)

func TestMatchesProjectedSubmissionFilters(t *testing.T) {
	created := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	from, before := created, created.Add(time.Second)
	view := SubmissionView{Submission: Submission{Language: "cpp/17", CreatedAt: created}, CurrentRevision: SubmissionRevision{VerdictCode: "accepted", Status: SubmissionStatusDone}}
	if !matchesProjectedFilters(view, SubmissionQuery{Statuses: []string{"wrong_answer", "accepted"}, Languages: []string{"go", "cpp/17"}, CreatedFrom: &from, CreatedBefore: &before}) {
		t.Fatal("expected all filter groups to match")
	}
	if matchesProjectedFilters(view, SubmissionQuery{Statuses: []string{"wrong_answer"}}) {
		t.Fatal("status OR filter should reject unmatched status")
	}
	if matchesProjectedFilters(view, SubmissionQuery{CreatedBefore: &created}) {
		t.Fatal("exclusive upper bound included equal timestamp")
	}
	view.ResultVisibility = "compile_only"
	view.CurrentRevision = SubmissionRevision{VerdictCode: "pending", Status: SubmissionStatusDone, CompilationFinishedAt: &created, CompilationStatus: "succeeded"}
	if !matchesProjectedFilters(view, SubmissionQuery{Statuses: []string{"submitted"}}) {
		t.Fatal("sealed successful compilation should project as submitted")
	}
	if matchesProjectedFilters(view, SubmissionQuery{Statuses: []string{"accepted"}}) {
		t.Fatal("sealed accepted verdict must not match")
	}
	view.CurrentRevision.CompilationStatus = "failed"
	if !matchesProjectedFilters(view, SubmissionQuery{Statuses: []string{"compile_error"}}) {
		t.Fatal("visible compile failure should match compile_error")
	}
}
