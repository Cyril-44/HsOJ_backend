package translate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

func TestCodexFinalAnswerPreservesSamplesDespiteProgressOutput(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then shift; translation_output="$1"; fi
  shift
done
cat > /dev/null
printf '%s' '{"fields":[{"id":"title","text":"加法"},{"id":"sections.0.title","text":"题面"},{"id":"sections.0.markdown","text":"求两个数的和。"},{"id":"sections.1.sample.explanation","text":"答案为五。"}]}' > "$translation_output"
printf 'provider progress output is not the final answer\n'
`
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	input, output, empty := " 2\t3\r\n", "5 \n", ""
	source := problem.LocalizedContent{
		Branch: "English", Language: "en-US", Title: "Addition", StatementMode: "custom",
		Sections: []problem.StatementSection{
			{Type: "markdown", Title: "Statement", Markdown: "Add two numbers."},
			{Type: "sample", Sample: &problem.StatementSample{Input: &input, Output: &output, Explanation: "The answer is five."}},
			{Type: "sample", Sample: &problem.StatementSample{Input: &empty, Output: &empty}},
		},
	}
	original := problem.CloneContent(source)
	translator := &Translator{load: func(context.Context, *Task) (Job, error) {
		return Job{SourceLanguage: "en-US", Content: source}, nil
	}}
	job, err := translator.buildJob(context.Background(), &Task{ID: uuid.New(), TargetLocale: "zh-CN"}, Config{Provider: ProviderCodex})
	if err != nil {
		t.Fatal(err)
	}
	want := problem.CloneContent(source)
	want.Title = "加法"
	want.Sections[0].Title, want.Sections[0].Markdown = "题面", "求两个数的和。"
	want.Sections[1].Sample.Explanation = "答案为五。"
	if !reflect.DeepEqual(job.Content, want) || !reflect.DeepEqual(source, original) {
		t.Fatalf("Codex translation changed samples or source: got=%#v want=%#v", job.Content, want)
	}
}
