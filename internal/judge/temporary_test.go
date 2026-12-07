package judge

import (
	"context"
	"github.com/google/uuid"
	"strings"
	"testing"
	"time"
)

func TestTemporarySubmissionPinsOwnedFilesWithoutCreatingProblem(t *testing.T) {
	s, problems, _, owner, _, _, objects := newJudgeFixture(t)
	before := len(problems.ListProblems(owner))
	input, _ := objects.Put(context.Background(), owner, "", strings.Repeat("1", 2048), "text/plain")
	answer, _ := objects.Put(context.Background(), owner, "", "2\n", "text/plain")
	source, _ := objects.Put(context.Background(), owner, "", "print(2)", "text/plain")
	metadata := &TemporaryInput{TypeCode: "traditional", SourceFileID: uuid.MustParse(source.ID), TimeLimitMS: 120000, MemoryLimitKB: 262144, Files: []TemporaryFile{{Name: "main.py", FileID: uuid.MustParse(source.ID)}, {Name: "one.in", FileID: uuid.MustParse(input.ID)}, {Name: "one.out", FileID: uuid.MustParse(answer.ID)}}}
	request := SubmissionInput{Actor: owner, Language: "python/3", Temporary: metadata, IdempotencyKey: "temporary-fixture"}
	var job Job
	view, err := s.Create(context.Background(), request, func(_ context.Context, value Job) error { job = value; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !view.Temporary || view.ProblemID != uuid.Nil || view.ProblemSlug != "" || len(problems.ListProblems(owner)) != before {
		t.Fatal("temporary data created or exposed a problem")
	}
	if job.ProblemID != view.ID.String() || job.Tests[0].Input != input.ID || job.Tests[0].Answer != answer.ID || job.Limits.CPUMs != 120000 || job.Sources[0].FileID != source.ID || job.Config.Checker.Kind != "default" {
		t.Fatal("temporary job lost pinned data", job)
	}
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	replay, err := s.Create(context.Background(), request, func(context.Context, Job) error { t.Fatal("duplicate job"); return nil })
	if err != nil || replay.ID != view.ID {
		t.Fatal("temporary replay failed", err)
	}
	if _, err := s.View(uuid.New(), view.ID); err != ErrSubmissionForbidden {
		t.Fatal("private temporary submission was visible", err)
	}
	public, _, err := s.ListPaged(owner, SubmissionQuery{Scope: "public", Page: 1, PageSize: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range public {
		if item.ID == view.ID {
			t.Fatal("temporary submission entered public plaza")
		}
	}
	results := JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: 1, Verdict: "accepted", CaseCount: 1, CaseResults: []CaseResult{{JobID: job.JobID, RunID: job.RunID, CaseID: job.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted"}}}
	setCaseArtifact(s, &results, owner, view.ProblemSlug, 0, "output", "2\n")
	if err := s.ApplyResult(results); err != nil {
		t.Fatal(err)
	}
	files, err := s.CaseFiles(owner, view.ID, view.CurrentRevision.ID, job.Tests[0].CaseID)
	if err != nil || len(files) < 3 {
		t.Fatal("temporary file descriptors missing", err)
	}
	if _, err := s.Rejudge(context.Background(), owner, view.ID, "repeat temporary test", func(_ context.Context, value Job) error {
		if value.Tests[0].Input != input.ID || value.Tests[0].Answer != answer.ID {
			t.Fatal("rejudge changed data")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	foreign, _ := objects.Put(context.Background(), uuid.New(), "", "secret", "text/plain")
	bad := *metadata
	bad.Files = append([]TemporaryFile(nil), metadata.Files...)
	bad.Files[1].FileID = uuid.MustParse(foreign.ID)
	request.Temporary = &bad
	request.IdempotencyKey = "foreign"
	if _, err := s.Create(context.Background(), request, nil); err != ErrInvalidSubmission {
		t.Fatal("foreign temporary input accepted", err)
	}
}

func TestSubmissionMetricSortingPrecedesPagination(t *testing.T) {
	s, _, _, owner, _, _, _ := newJudgeFixture(t)
	ids := []uuid.UUID{}
	for i, metric := range []struct{ time, memory int64 }{{10, 100}, {4, 400}, {4, 200}} {
		var job Job
		view, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)", Reason: "sort fixture"}, func(_ context.Context, j Job) error { job = j; return nil })
		if err != nil {
			t.Fatal(err)
		}
		result := JobResult{JobID: job.JobID, RunID: job.RunID, Attempt: 1, Verdict: "accepted", CaseCount: len(job.Tests), TotalTimeMS: metric.time * int64(len(job.Tests)), PeakMemoryKB: metric.memory}
		for n, item := range job.Tests {
			result.CaseResults = append(result.CaseResults, CaseResult{JobID: job.JobID, RunID: job.RunID, CaseID: item.CaseID, CaseNo: n + 1, Verdict: "accepted", TimeMS: metric.time, PeakMemoryKB: metric.memory})
		}
		if err := s.ApplyResult(result); err != nil {
			t.Fatal(i, err)
		}
		ids = append(ids, view.ID)
	}
	queued, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	order, err := ParseSubmissionSort("maxTimeMs:asc,peakMemoryKb:asc")
	if err != nil {
		t.Fatal(err)
	}
	first, total, err := s.ListPaged(owner, SubmissionQuery{ProblemSlug: "judge-task", Sort: order, Page: 1, PageSize: 2})
	if err != nil || total != 4 || len(first) != 2 || first[0].ID != ids[2] || first[1].ID != ids[1] {
		t.Fatal("multikey page order changed", first, total, err)
	}
	last, _, err := s.ListPaged(owner, SubmissionQuery{ProblemSlug: "judge-task", Sort: order, Page: 2, PageSize: 2})
	if err != nil || last[0].ID != ids[0] || last[1].ID != queued.ID {
		t.Fatal("missing metrics did not sort last", err)
	}
	for _, bad := range []string{
		"peakMemoryKb:asc,peakMemoryKb:desc",
		"source:asc",
		"totalTimeMs:unknown",
		"maxTimeMs",
		"createdAt:asc,score:desc,totalTimeMs:asc,maxTimeMs:asc,peakMemoryKb:asc,codeBytes:asc,language:asc,score:asc",
	} {
		if _, err := ParseSubmissionSort(bad); err == nil {
			t.Fatal("invalid sort accepted", bad)
		}
	}
	if all7, err := ParseSubmissionSort("createdAt:asc,score:desc,totalTimeMs:asc,maxTimeMs:asc,peakMemoryKb:asc,codeBytes:desc,language:asc"); err != nil || len(all7) != 7 {
		t.Fatalf("all 7 sort keys rejected: %v %v", all7, err)
	}
	hidden := []SubmissionView{{Submission: Submission{ID: uuid.New()}, ResultVisibility: "compile_only", CurrentRevision: SubmissionRevision{Status: SubmissionStatusDone, MaxTimeMS: 1}}, {Submission: Submission{ID: uuid.New()}, ResultVisibility: "compile_only", CurrentRevision: SubmissionRevision{Status: SubmissionStatusDone, MaxTimeMS: 100}}}
	sortSubmissionViews(hidden, order)
	once := hidden[0].ID
	hidden[0].CurrentRevision.MaxTimeMS = 10000
	sortSubmissionViews(hidden, order)
	if hidden[0].ID != once {
		t.Fatal("hidden results influenced sorting")
	}

	// Score sorting respects compile_only / pending visibility and does not leak hidden scores.
	idA, idB, idC, idD := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := queued.CreatedAt
	rows := []SubmissionView{
		{Submission: Submission{ID: idA, Language: "cpp/20", CodeBytes: 120, CreatedAt: now.Add(1 * time.Second)}, ResultVisibility: "compile_only", CurrentRevision: SubmissionRevision{Status: SubmissionStatusDone, Score: 100}},
		{Submission: Submission{ID: idB, Language: "go", CodeBytes: 80, CreatedAt: now.Add(2 * time.Second)}, CurrentRevision: SubmissionRevision{Status: SubmissionStatusDone, Score: 50}},
		{Submission: Submission{ID: idC, Language: "cpp/14", CodeBytes: 200, CreatedAt: now.Add(3 * time.Second)}, CurrentRevision: SubmissionRevision{Status: SubmissionStatusDone, Score: 90}},
		{Submission: Submission{ID: idD, Language: "output_only", CodeBytes: 0, CreatedAt: now.Add(4 * time.Second)}, CurrentRevision: SubmissionRevision{Status: SubmissionStatusQueued, Score: 100}},
	}
	scoreOrder, _ := ParseSubmissionSort("score:desc")
	sortSubmissionViews(rows, scoreOrder)
	if rows[0].ID != idC || rows[1].ID != idB || rows[2].ID != idD || rows[3].ID != idA {
		t.Fatalf("score:desc order mismatch: %v %v %v %v", rows[0].ID, rows[1].ID, rows[2].ID, rows[3].ID)
	}
	codeOrder, _ := ParseSubmissionSort("codeBytes:asc")
	sortSubmissionViews(rows, codeOrder)
	if rows[0].ID != idB || rows[1].ID != idA || rows[2].ID != idC || rows[3].ID != idD {
		t.Fatalf("codeBytes:asc order mismatch: %v %v %v %v", rows[0].ID, rows[1].ID, rows[2].ID, rows[3].ID)
	}
	langOrder, _ := ParseSubmissionSort("language:asc")
	sortSubmissionViews(rows, langOrder)
	if rows[0].ID != idC || rows[1].ID != idA || rows[2].ID != idB || rows[3].ID != idD {
		t.Fatalf("language:asc order mismatch: %v %v %v %v", rows[0].ID, rows[1].ID, rows[2].ID, rows[3].ID)
	}
	timeAsc, _ := ParseSubmissionSort("createdAt:asc")
	sortSubmissionViews(rows, timeAsc)
	if rows[0].ID != idA || rows[1].ID != idB || rows[2].ID != idC || rows[3].ID != idD {
		t.Fatalf("createdAt:asc order mismatch: %v %v %v %v", rows[0].ID, rows[1].ID, rows[2].ID, rows[3].ID)
	}
}

func TestAllProblemSubmissionScopeRequiresAdminAndShowsPrivateAttempts(t *testing.T) {
	s, _, identities, owner, _, _, _ := newJudgeFixture(t)
	other, _, err := identities.Register("judge-other@example.com", "password1234", "Other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(context.Background(), SubmissionInput{Actor: other.ID, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ListPaged(owner, SubmissionQuery{Scope: "all", ProblemSlug: "judge-task", Page: 1, PageSize: 10}); err != ErrSubmissionForbidden {
		t.Fatalf("ordinary account all-scope error = %v", err)
	}
	if _, _, err := s.ListPaged(owner, SubmissionQuery{Scope: "all"}); err != ErrSubmissionForbidden {
		t.Fatalf("unauthorized missing-slug query error = %v", err)
	}
	if err := identities.SetRole(owner, "moderator"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ListPaged(owner, SubmissionQuery{Scope: "all", ProblemSlug: "judge-task"}); err != ErrSubmissionForbidden {
		t.Fatalf("moderator all-scope error = %v", err)
	}
	if err := identities.SetRole(owner, "admin"); err != nil {
		t.Fatal(err)
	}
	items, total, err := s.ListPaged(owner, SubmissionQuery{Scope: "all", ProblemSlug: "judge-task", Page: 1, PageSize: 10})
	if err != nil || total != 1 || len(items) != 1 || items[0].UserID != other.ID {
		t.Fatalf("admin all-scope did not expose the private cross-account attempt: items=%d total=%d err=%v", len(items), total, err)
	}
	if _, _, err := s.ListPaged(owner, SubmissionQuery{Scope: "all", ProblemSlug: "   ", Page: 1, PageSize: 10}); err != ErrInvalidSubmission {
		t.Fatalf("admin missing-slug query error = %v", err)
	}
}

func TestTemporaryFileRolesAndOwnership(t *testing.T) {
	s, _, _, owner, _, _, objects := newJudgeFixture(t)
	add := func(name, content string) TemporaryFile {
		object, err := objects.Put(context.Background(), owner, "", content, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		return TemporaryFile{Name: name, FileID: uuid.MustParse(object.ID)}
	}
	source, input, answer, checker, interactor := add("main.py", "print(2)"), add("1.in", ""), add("1.out", "2"), add("checker.cpp", "int main(){}"), add("interactor.cpp", "int main(){}")
	for _, fixture := range []struct {
		name, kind  string
		files       []TemporaryFile
		wantChecker bool
		invalid     bool
	}{
		{"normal", "traditional", []TemporaryFile{source, input, answer}, false, false},
		{"special", "traditional", []TemporaryFile{source, input, answer, checker}, true, false},
		{"interactive", "interactive", []TemporaryFile{source, input, interactor}, false, false},
		{"interactive-checker", "interactive", []TemporaryFile{source, input, interactor, checker}, true, false},
		{"missing-answer", "traditional", []TemporaryFile{source, input}, false, true},
		{"missing-interactor", "interactive", []TemporaryFile{source, input, answer}, false, true},
		{"unsupported-format", "communication", []TemporaryFile{source, input, answer}, false, true},
		{"unrelated-code", "traditional", []TemporaryFile{source, input, answer, add("unused.cpp", "code")}, false, true},
		{"ambiguous-answer", "traditional", []TemporaryFile{source, input, answer, add("1.ans", "2")}, false, true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			request := SubmissionInput{Actor: owner, Language: "python/3", Temporary: &TemporaryInput{TypeCode: fixture.kind, SourceFileID: source.FileID, Files: fixture.files}}
			var job Job
			_, err := s.Create(context.Background(), request, func(_ context.Context, j Job) error { job = j; return nil })
			if fixture.invalid {
				if err != ErrInvalidSubmission {
					t.Fatalf("expected invalid submission, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := job.Validate(); err != nil {
				t.Fatal(err)
			}
			if fixture.wantChecker && (job.Config.Checker == nil || job.Config.Checker.Source.FileID != checker.FileID.String()) {
				t.Fatal("checker was not pinned", job.Config)
			}
			if fixture.kind == "interactive" && job.Config.Interactor.FileID != interactor.FileID.String() {
				t.Fatal("interactor was not pinned")
			}
		})
	}
	foreign, _ := objects.Put(context.Background(), uuid.New(), "", "secret", "text/plain")
	for _, role := range []string{"main.py", "checker.cpp", "interactor.cpp", "1.in"} {
		files := []TemporaryFile{source, input, answer, checker, interactor}
		sourceID := source.FileID
		for i := range files {
			if files[i].Name == role {
				files[i].FileID = uuid.MustParse(foreign.ID)
				if role == "main.py" {
					sourceID = files[i].FileID
				}
			}
		}
		_, err := s.Create(context.Background(), SubmissionInput{Actor: owner, Language: "python/3", Temporary: &TemporaryInput{TypeCode: "interactive", SourceFileID: sourceID, Files: files}}, nil)
		if err != ErrInvalidSubmission {
			t.Fatalf("foreign %s accepted: %v", role, err)
		}
	}
}

func TestTemporaryEditorCodePinsExactTextAndRejectsAmbiguousSource(t *testing.T) {
	s, _, _, owner, _, _, objects := newJudgeFixture(t)
	input, _ := objects.Put(context.Background(), owner, "", "1\n", "")
	answer, _ := objects.Put(context.Background(), owner, "", "2\n", "")
	code := "print(2)\n#" + strings.Repeat("x", 4096) + "\n# EDITOR-TAIL"
	metadata := TemporaryInput{TypeCode: "traditional", Source: code, Files: []TemporaryFile{{Name: "1.in", FileID: uuid.MustParse(input.ID)}, {Name: "1.out", FileID: uuid.MustParse(answer.ID)}}}
	request := SubmissionInput{Actor: owner, Language: "python/3", Temporary: &metadata, IdempotencyKey: "editor-inline"}
	var job Job
	view, err := s.Create(context.Background(), request, func(_ context.Context, j Job) error { job = j; return nil })
	if err != nil {
		t.Fatal(err)
	}
	actual, err := objects.Get(context.Background(), job.Sources[0].FileID)
	if err != nil || actual != code || view.Source == nil || *view.Source != code {
		t.Fatal("editor source was truncated or replaced", err)
	}
	replay, err := s.Create(context.Background(), request, nil)
	if err != nil || replay.ID != view.ID {
		t.Fatal("editor replay changed submission", err)
	}
	if _, err := s.Rejudge(context.Background(), owner, view.ID, "repeat editor source", func(_ context.Context, j Job) error {
		actual, e := objects.Get(context.Background(), j.Sources[0].FileID)
		if e != nil || actual != code {
			t.Fatal("rejudge lost editor code", e)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"", " \n", strings.Repeat("x", (1<<20)+1)} {
		bad := metadata
		bad.Source = value
		if _, err := s.Create(context.Background(), SubmissionInput{Actor: owner, Language: "python/3", Temporary: &bad}, nil); err != ErrInvalidSubmission {
			t.Fatal("invalid editor source accepted", err)
		}
	}
	other := metadata
	other.Source = code + "\n# changed"
	request.Temporary = &other
	if _, err := s.Create(context.Background(), request, nil); err != ErrInvalidSubmission {
		t.Fatal("same idempotency key accepted changed code", err)
	}
	source, _ := objects.Put(context.Background(), owner, "", "print(3)", "")
	both := metadata
	both.SourceFileID = uuid.MustParse(source.ID)
	both.Files = append(both.Files, TemporaryFile{Name: "main.py", FileID: both.SourceFileID})
	if _, err := s.Create(context.Background(), SubmissionInput{Actor: owner, Language: "python/3", Temporary: &both}, nil); err != ErrInvalidSubmission {
		t.Fatal("two competing sources accepted", err)
	}
}
