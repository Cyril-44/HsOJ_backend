package judge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

func TestOutputAnswersRetainFullFilesPermissionsAndRejudge(t *testing.T) {
	s, problems, identities, owner, _, _, objects := newJudgeFixture(t)
	groups := []problem.DraftGroup{
		{Name: "first", Score: 50, ScoringType: "sum", Cases: []problem.DraftCase{
			{Type: "output_only", ExpectedOutput: problem.Asset{Text: "reference one"}, Config: map[string]any{"submissionFile": "first.out"}},
		}},
		{Name: "second", Score: 50, ScoringType: "sum", Cases: []problem.DraftCase{
			{Type: "output_only", ExpectedOutput: problem.Asset{Text: "reference two"}},
		}},
	}
	if _, err := scoredProblems(t, s, owner, "output-files", "output_only", groups, nil); err != nil {
		t.Fatal(err)
	}
	data, err := problems.LatestPublishedTestData(owner, "output-files")
	if err != nil {
		t.Fatal(err)
	}
	names, _ := problem.OutputFiles(data)
	if strings.Join(names, ",") != "first.out,answer2.out" {
		t.Fatalf("names: %v", names)
	}
	input := SubmissionInput{Actor: owner, ProblemSlug: "output-files", IdempotencyKey: "answers-once", Answers: []AnswerInput{
		{Name: "first.out", Data: []byte(strings.Repeat("中", 600) + "\nEND")},
		{Name: "answer2.out", Data: []byte{}},
	}}
	var jobs []Job
	created, err := s.Create(context.Background(), input, capturePublisher(&jobs))
	if err != nil {
		t.Fatal(err)
	}
	if len(created.Answers) != 2 || len(jobs) != 1 || len(jobs[0].Sources) != 0 || jobs[0].Language != "" {
		t.Fatal("output files were treated as program source")
	}
	for i, file := range created.Answers {
		if len(file.Preview) > 1024 || !utf8.ValidString(file.Preview) {
			t.Fatal("invalid preview")
		}
		content, err := objects.Get(context.Background(), file.FileID)
		if err != nil || content != string(input.Answers[i].Data) || jobs[0].Tests[i].Submission != file.FileID {
			t.Fatal("full answer or testcase mapping lost")
		}
	}
	if !created.Answers[0].Truncated || created.Answers[1].Truncated {
		t.Fatal("incorrect truncation metadata")
	}
	// Upload order does not create a different logical submission.
	input.Answers[0], input.Answers[1] = input.Answers[1], input.Answers[0]
	replayed, err := s.Create(context.Background(), input, capturePublisher(&jobs))
	if err != nil || replayed.ID != created.ID || len(jobs) != 1 {
		t.Fatal("idempotent replay changed submission")
	}
	input.Answers[0].Data = []byte("different")
	if _, err := s.Create(context.Background(), input, nil); !errors.Is(err, ErrInvalidSubmission) {
		t.Fatal("changed content reused an idempotency key")
	}
	other, _, err := identities.Register("output-reader@example.com", "password1234", "Reader")
	if err != nil {
		t.Fatal(err)
	}
	private, err := s.View(other.ID, created.ID)
	if !errors.Is(err, ErrSubmissionForbidden) || private.SourceAvailable || len(private.Answers) != 0 {
		t.Fatal("private answers leaked")
	}
	input.IdempotencyKey, input.OpenSource = "shared-answers", boolPointer(true)
	input.Public = boolPointer(true)
	public, err := s.Create(context.Background(), input, nil)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := s.View(other.ID, public.ID)
	if err != nil || len(shared.Answers) != 2 {
		t.Fatal("open-source answers unavailable")
	}
	if listed := s.List(other.ID); len(listed) != 1 || len(listed[0].Answers) != 0 {
		t.Fatal("list embedded answer previews")
	}
	rejudged, err := s.Rejudge(context.Background(), owner, created.ID, "repeat original answers", capturePublisher(&jobs))
	if err != nil {
		t.Fatal(err)
	}
	if len(rejudged.Revisions) != 2 || rejudged.CurrentRevision.SourceSHA256 != created.CurrentRevision.SourceSHA256 {
		t.Fatal("immutable submission history lost")
	}
	for i, test := range jobs[1].Tests {
		if test.Submission != jobs[0].Tests[i].Submission {
			t.Fatal("rejudge replaced an original answer")
		}
	}
	for _, invalid := range [][]AnswerInput{
		{{Name: "first.out", Data: []byte("missing second")}},
		{{Name: "first.out"}, {Name: "first.out"}},
		{{Name: "first.out"}, {Name: "../answer2.out"}},
		{{Name: "first.out"}, {Name: "unrelated.out"}},
	} {
		if err := validateAnswers(invalid, data); !errors.Is(err, ErrInvalidSubmission) {
			t.Fatalf("accepted invalid answers: %v", invalid)
		}
	}
}

func TestOutputAnswerRejudgeAfterAddingRequiredFiles(t *testing.T) {
	s, owner, original, _ := scoredFixture(t, "output_only", []problem.DraftGroup{typedGroup("answers", 1, "sum", "output_only")})
	identities := s.identities.(*testIdentities)
	if err := identities.SetRole(owner, "admin"); err != nil {
		t.Fatal(err)
	}
	second, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: original.ProblemSlug, Answers: []AnswerInput{{Name: "answer1.out", Data: []byte("42\n")}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(s.items[original.ID].answers)
	published, err := publishDataset(s.problems.(*problem.Service), owner, original.ProblemSlug, datasetInput{
		Groups: []problem.DraftGroup{typedGroup("expanded answers", 3, "sum", "output_only")}, Reason: "add two testcases",
	})
	if err != nil {
		t.Fatal(err)
	}
	var jobs []Job
	updated, err := s.Rejudge(context.Background(), owner, original.ID, "new dataset", capturePublisher(&jobs))
	if err != nil {
		t.Fatalf("old answer set blocked rejudge: %v", err)
	}
	if len(jobs) != 1 || len(jobs[0].Tests) != 3 || jobs[0].Tests[0].Submission != original.Answers[0].FileID || jobs[0].Tests[1].Submission != "" || jobs[0].Tests[2].Submission != "" {
		t.Fatalf("missing answers must stay missing, not become empty files: %+v", jobs)
	}
	if err := jobs[0].Validate(); err != nil {
		t.Fatalf("missing answer job rejected: %v", err)
	}
	if updated.CurrentRevision.TestdataRevisionID != published.PublishedRevisionID || updated.Revisions[0].TestdataRevisionID != original.CurrentRevision.TestdataRevisionID {
		t.Fatal("rejudge did not preserve the original evaluation snapshot")
	}
	queued := len(s.pendingJobs)
	count, err := s.RejudgeProblem(context.Background(), owner, original.ProblemSlug, "batch new dataset")
	if err != nil || count != 2 || len(s.pendingJobs) != queued+2 {
		t.Fatalf("batch rejected old answer sets: count=%d err=%v", count, err)
	}
	for _, id := range []uuid.UUID{original.ID, second.ID} {
		if s.items[id].currentRevision().TestdataRevisionID != published.PublishedRevisionID {
			t.Fatal("batch did not pin latest published data")
		}
	}
	after, _ := json.Marshal(s.items[original.ID].answers)
	if string(before) != string(after) {
		t.Fatal("rejudge changed the submitted files")
	}
	if _, err := s.Create(context.Background(), SubmissionInput{Actor: owner, ProblemSlug: original.ProblemSlug, Answers: []AnswerInput{{Name: "answer1.out"}}}, nil); !errors.Is(err, ErrInvalidSubmission) {
		t.Fatal("new submission accepted an incomplete answer set")
	}
}
