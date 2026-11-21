package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/ci/testutil"
	"hsoj/internal/auth"
	"hsoj/internal/problem"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
	"hsoj/internal/translate"
)

// Exercise the durable queue, provider HTTP, problem revisions and SQL reads
// together. Incomplete provider replies must leave both content and history
// untouched; immutable sample/PDF data never comes from the provider.
func TestSQLTranslationPreservesStatementDataAndRejectsIncompleteReplies(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("translation-a", "translation-r", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	owner, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "translation owner")
	if err != nil {
		t.Fatal(err)
	}
	operator, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "translation operator")
	if err != nil {
		t.Fatal(err)
	}
	domains := teamModel.NewService(accounts)
	if err := domains.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	openProblems := func() *problem.Service {
		s := problem.NewService(sqlProblemIdentities{accounts, domains})

		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	writer, reader := openProblems(), openProblems()
	input, output, empty := " \t2 3\r\n\n", "5 \n", ""
	pdfID := uuid.New()
	inputFence := "```input\r\n \t2 3\r\n\n```\r\n"
	outputFence := "   ~~~~output\n5 \t\n   ~~~~~\n"
	sources := []problem.LocalizedContent{
		{Branch: "standard", Language: "en-US", Title: "Sum", StatementMode: "standard", Statement: "Add two integers.",
			InputSpec: "Read two integers.", OutputSpec: "Print their sum.", Constraints: "$0 \\le n \\le 10$.",
			Samples: []problem.StatementSample{{Input: &input, Output: &output, Explanation: "The sum is five."}, {Input: &empty, Output: &empty, Explanation: " \n\t"}}},
		{Branch: "custom", Language: "en-US", Title: "Custom sum", StatementMode: "custom", Sections: []problem.StatementSection{
			{Type: "markdown", Title: "Statement", Markdown: "Add the numbers."},
			{Type: "sample", Title: "Example one", Sample: &problem.StatementSample{Input: &input, Output: &output, Explanation: "Their sum is five."}},
			{Type: "pdf", Title: "Attachment", PDFFileID: &pdfID},
			{Type: "sample", Title: "Empty example", Sample: &problem.StatementSample{Input: &empty, Output: &empty}},
			{Type: "markdown", Title: "Limits", Markdown: "$n \\le 10$"},
		}},
		{Branch: "markdown", Language: "en-US", Title: "Markdown sum", StatementMode: "markdown", Statement: "Sample input\n" + inputFence + "Sample output\n" + outputFence},
		{Branch: "pdf", Language: "en-US", Title: "PDF sum", StatementMode: "pdf", PDFFileID: &pdfID},
	}
	wants := []problem.LocalizedContent{
		{StatementMode: "standard", Title: "Translated title", Statement: "Translated statement", InputSpec: "Translated inputSpec", OutputSpec: "Translated outputSpec", Constraints: "Translated constraints",
			Samples: []problem.StatementSample{{Input: &input, Output: &output, Explanation: "Translated samples.0.explanation"}, {Input: &empty, Output: &empty, Explanation: " \n\t"}}},
		{StatementMode: "custom", Title: "Translated title", Sections: []problem.StatementSection{
			{Type: "markdown", Title: "Translated sections.0.title", Markdown: "Translated sections.0.markdown"},
			{Type: "sample", Title: "Translated sections.1.title", Sample: &problem.StatementSample{Input: &input, Output: &output, Explanation: "Translated sections.1.sample.explanation"}},
			{Type: "pdf", Title: "Translated sections.2.title", PDFFileID: &pdfID},
			{Type: "sample", Title: "Translated sections.3.title", Sample: &problem.StatementSample{Input: &empty, Output: &empty}},
			{Type: "markdown", Title: "Translated sections.4.title", Markdown: "Translated sections.4.markdown"},
		}},
		{StatementMode: "markdown", Title: "Translated title", Statement: "Translated statement\n" + inputFence + outputFence},
		{StatementMode: "pdf", Title: "Translated title", PDFFileID: &pdfID},
	}
	var requests atomic.Int32
	var responseMode atomic.Value
	responseMode.Store("")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		document, err := testutil.ReadTranslationRequest(r)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if document.SourceLanguage != "en-US" || document.TargetLanguage != "zh-CN" {
			t.Errorf("incorrect translation direction: %s -> %s", document.SourceLanguage, document.TargetLanguage)
		}
		if document.Content.StatementMode == "standard" && !reflect.DeepEqual(document.Content.Samples, sources[0].Samples) {
			t.Error("provider did not receive original sample context")
		}
		fields := []map[string]any{}
		for _, id := range document.Fields {
			text := "Translated " + id
			if id == "statement" && len(document.Literals) > 0 {
				for _, literal := range document.Literals {
					text += "\n" + literal.Token
				}
			}
			fields = append(fields, map[string]any{"id": id, "text": text})
		}
		mode := responseMode.Load().(string)
		answer := map[string]any{"fields": fields}
		switch mode {
		case "missing field":
			answer["fields"] = fields[:len(fields)-1]
		case "duplicate field":
			answer["fields"] = append(fields, fields[0])
		case "sample rewrite":
			answer["fields"] = append(fields, map[string]any{"id": "samples.0.input", "text": "changed"})
		case "blank title":
			fields[0]["text"] = " \n\t"
		case "null title":
			fields[0]["text"] = nil
		case "unexpected content":
			answer["content"] = document.Content
		case "omitted code":
			fields[1]["text"] = "Translated statement"
		case "duplicated code":
			fields[1]["text"] = fields[1]["text"].(string) + document.Literals[0].Token
		case "reordered code":
			fields[1]["text"] = document.Literals[1].Token + "\n" + document.Literals[0].Token
		case "wrapped code":
			fields[1]["text"] = "```markdown\n" + fields[1]["text"].(string) + "\n```"
		}
		raw, _ := json.Marshal(answer)
		if mode == "truncated JSON" {
			raw = raw[:len(raw)-1]
		}
		if mode == "trailing content" {
			raw = append(raw, []byte("\n{}")...)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": string(raw)}}}}); err != nil {
			t.Error(err)
		}
	}))
	defer provider.Close()
	worker := translate.NewDatabase(db.DB, 1,
		func(ctx context.Context, job translate.Job) error {
			content := job.Content
			content.Branch, content.Language = "AI-英译中-"+job.CreatedDay, job.TargetLanguage
			_, err := writer.ApplyTranslatedBranch(job.Actor, job.ProblemSlug, content, "AI translation regression")
			return err
		},
		func(ctx context.Context, task *translate.Task) (translate.Job, error) {
			detail, err := reader.Problem(task.Actor, task.ProblemSlug)
			if err != nil {
				return translate.Job{}, err
			}
			for _, branch := range detail.CurrentRevision.Branches {
				if branch.Branch == task.SourceBranch {
					return translate.Job{ProblemSlug: task.ProblemSlug, Actor: task.Actor, SourceBranch: branch.Branch, SourceLanguage: branch.Language, CreatedDay: "20261011", Content: branch}, nil
				}
			}
			return translate.Job{}, fmt.Errorf("source branch not found")
		},
	)
	defer worker.Close()
	if err := worker.UpdateConfig(operator.ID, translate.Config{Provider: "openai-compatible", BaseURL: provider.URL, Model: "fixture", APIKey: "fixture", Concurrency: 1}); err != nil {
		t.Fatal(err)
	}
	wait := func(t *testing.T, task translate.Task) translate.Task {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			current, ok := worker.Task(task.ID)
			if ok && (current.Status == translate.StatusDone || current.Status == translate.StatusFailed) {
				return current
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("translation task timed out")
		return translate.Task{}
	}
	slugs := make([]string, len(sources))
	for i, source := range sources {
		t.Run(source.StatementMode, func(t *testing.T) {
			slug := "translation-" + uuid.NewString()
			slugs[i] = slug
			created, err := writer.CreateProblem(owner.ID, problem.ProblemInput{Slug: slug, Branches: []problem.LocalizedContent{source}, TypeCode: "traditional", Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := publishStatement(writer, owner.ID, slug, created.CurrentRevisionID, "publish translation source"); err != nil {
				t.Fatal(err)
			}
			if _, err := grantProblem(writer, owner.ID, slug, problem.GrantInput{Subject: problem.SubjectUser, SubjectID: operator.ID, Permission: problem.PermissionEdit, Effect: problem.EffectAllow, Reason: "delegate translation"}); err != nil {
				t.Fatal(err)
			}
			before := requests.Load()
			task, err := worker.Enqueue(slug, source.Branch, "zh-CN", operator.ID)
			if err != nil {
				t.Fatal(err)
			}
			if finished := wait(t, task); finished.Status != translate.StatusDone {
				t.Fatalf("translation failed: %s", finished.Error)
			}
			if requests.Load() != before+1 {
				t.Fatalf("translation must use a single provider request, count=%d", requests.Load()-before)
			}
			// A fresh service reads the committed rows, not the worker's memory.
			detail, err := openProblems().Problem(owner.ID, slug)
			if err != nil {
				t.Fatal(err)
			}
			want := wants[i]
			want.Branch, want.Language = "AI-英译中-20261011", "zh-CN"
			branches := detail.CurrentRevision.Branches
			if len(branches) != 2 || !reflect.DeepEqual(branches[0], source) || !reflect.DeepEqual(branches[1], want) {
				t.Fatalf("statement data changed:\n got: %#v\nwant: %#v", branches, []problem.LocalizedContent{source, want})
			}
			if detail.CurrentRevision.RevisionNo != 3 || detail.CurrentRevision.CreatedBy != operator.ID || detail.CurrentRevision.State != problem.StateDraft {
				t.Fatalf("translation revision or author missing: %+v", detail.CurrentRevision)
			}
		})
	}
	for _, mode := range []string{"missing field", "duplicate field", "sample rewrite", "blank title", "null title", "unexpected content", "truncated JSON", "trailing content", "omitted code", "duplicated code", "reordered code", "wrapped code"} {
		t.Run(mode, func(t *testing.T) {
			index := 0
			if strings.Contains(mode, "code") {
				index = 2
			}
			slug := slugs[index]
			before, err := reader.Problem(owner.ID, slug)
			if err != nil {
				t.Fatal(err)
			}
			historyCount := func() int {
				t.Helper()
				var count int
				if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name IN ('problem.problems','problem.revisions') AND (entity_id=$1 OR parent_id=$1)`, before.ID.String()).Scan(&count); err != nil {
					t.Fatal(err)
				}
				return count
			}
			historyBefore := historyCount()
			responseMode.Store(mode)
			task, err := worker.Enqueue(slug, sources[index].Branch, "zh-CN", operator.ID)
			if err != nil {
				t.Fatal(err)
			}
			if finished := wait(t, task); finished.Status != translate.StatusFailed || finished.Error == "" {
				t.Fatalf("invalid provider result must fail: %+v", finished)
			}
			after, err := openProblems().Problem(owner.ID, slug)
			if err != nil || !reflect.DeepEqual(before, after) || historyCount() != historyBefore {
				t.Fatalf("failed translation overwrote a branch or wrote problem history: %v", err)
			}
			var taskHistory int
			if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name='translate.tasks' AND entity_id=$1`, task.ID.String()).Scan(&taskHistory); err != nil || taskHistory != 3 {
				t.Fatalf("failed task history missing: rows=%d err=%v", taskHistory, err)
			}
		})
	}
}
