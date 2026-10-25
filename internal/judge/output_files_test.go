package judge

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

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
