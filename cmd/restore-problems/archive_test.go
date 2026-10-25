package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/problem"
)

func fixture() (*legacyProblem, problem.TestDataRevision) {
	id, rev, owner, file := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	input, output := "\t中文\\n\n\n", "\n"
	p := &legacyProblem{Problem: problem.Problem{ID: id, Slug: "restore-fixture", OwnerID: owner, BankID: uuid.New(), CurrentRevisionID: rev}, Meta: json.RawMessage(`{"tagNames":[],"difficulty":3}`)}
	p.Revisions = []legacyRevision{{Revision: problem.Revision{ID: rev, ProblemID: id, RevisionNo: 1, CreatedBy: owner, CreatedAt: time.Date(2026, 9, 25, 18, 0, 0, 0, time.UTC), State: problem.StateActive, Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144, TypeCode: "traditional"}, Locales: []legacyLocale{
		{Locale: "zh-CN", LocalizedContent: problem.LocalizedContent{Title: "中文", StatementMode: "standard", Samples: []problem.StatementSample{{Input: &input, Output: &output}}}},
		{Locale: "en-US", LocalizedContent: problem.LocalizedContent{Title: "English", StatementMode: "custom", Sections: []problem.StatementSection{{Type: "sample", Sample: &problem.StatementSample{Input: &input, Output: &output, Explanation: "\n解释\n"}}}}},
	}}}
	p.Drafts = []legacyDraft{{TypeCode: "traditional", UpdatedAt: time.Now(), UpdatedBy: owner, Groups: []legacyDraftGroup{{ScoreWeight: 100, DraftGroup: problem.DraftGroup{Name: "default", Ordinal: 1, ScoringType: "sum"}, Cases: []legacyDraftCase{{Weight: 1, DraftCase: problem.DraftCase{Type: "traditional", Input: problem.Asset{FileID: file}, ExpectedOutput: problem.Asset{FileID: file}}}}}}}}
	test := problem.TestDataRevision{ID: uuid.New(), ProblemID: id, ProblemRevisionID: rev, RevisionNo: 1, CreatedBy: owner, Groups: []problem.Group{{Score: 100, Name: "default", Cases: []problem.Case{{Type: "traditional", Input: problem.Asset{FileID: file}, ExpectedOutput: problem.Asset{FileID: file}}}}}}
	return p, test
}

func TestCopyTextPreservesSampleBytes(t *testing.T) {
	source := "中文\tline\n\n\\n\\test\r\n"
	raw, _ := json.Marshal(map[string]string{"input": source})
	escaped := strings.NewReplacer("\\", "\\\\", "\t", "\\t", "\n", "\\n", "\r", "\\r").Replace(string(raw))
	decoded, e := copyText(escaped)
	if e != nil {
		t.Fatal(e)
	}
	var got map[string]string
	if e = json.Unmarshal([]byte(decoded), &got); e != nil {
		t.Fatal(e)
	}
	if got["input"] != source {
		t.Fatalf("sample changed: %q != %q", got["input"], source)
	}
	if got, e := copyText(`\101\x42\\`); e != nil || got != "AB\\" {
		t.Fatalf("COPY escapes: %q %v", got, e)
	}
	if _, e = copyText("trailing\\"); e == nil {
		t.Fatal("accepted truncated escape")
	}
}

func TestLanguageMappingAndMissingFileDraft(t *testing.T) {
	p, test := fixture()
	actor := uuid.New()
	original := p.Revisions[0].CreatedBy
	rows, report, e := problemRows(p, []problem.TestDataRevision{test}, actor, uuid.New(), map[uuid.UUID]bool{}, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if report.MissingFiles != 1 {
		t.Fatalf("expected distinct missing refs, got %d", report.MissingFiles)
	}
	revisions := []problem.Revision{}
	for _, r := range rows {
		if strings.Contains(string(r.Raw), `"locales"`) || strings.Contains(string(r.Raw), `"scoreWeight"`) || strings.Contains(string(r.Raw), `"weight"`) {
			t.Fatal("legacy fields persisted")
		}
		if r.Table == "problem.revisions" {
			var rev problem.Revision
			if e = json.Unmarshal(r.Raw, &rev); e != nil {
				t.Fatal(e)
			}
			revisions = append(revisions, rev)
		}
		if r.Table == "problem.drafts" {
			var d struct{ Groups []problem.DraftGroup }
			if e = json.Unmarshal(r.Raw, &d); e != nil {
				t.Fatal(e)
			}
			if d.Groups[0].Score != 100 {
				t.Fatal("score lost")
			}
		}
	}
	if len(revisions) != 2 || revisions[0].CreatedBy != original || revisions[0].State != problem.StateActive {
		t.Fatal("historical authorship/state changed")
	}
	current := revisions[1]
	if current.State != problem.StateDraft || current.PublishedAt != nil || current.CreatedBy != actor {
		t.Fatal("missing files remained judge-ready")
	}
	if current.Branches[0].Branch != "Default" || current.Branches[0].Language != "en-US" || current.Branches[1].Branch != "AI-英译中-20260926" || current.Branches[1].Language != "zh-CN" {
		t.Fatalf("wrong mapping: %+v", current.Branches)
	}
	got := current.Branches[0].Sections[0].Sample
	want := p.Revisions[0].Locales[1].Sections[0].Sample
	if *got.Input != *want.Input || *got.Output != *want.Output || got.Explanation != want.Explanation {
		t.Fatal("sample changed")
	}
}

func TestBranchNamesStayStableAcrossHistory(t *testing.T) {
	p, _ := fixture()
	next := p.Revisions[0]
	next.ID = uuid.New()
	next.RevisionNo = 2
	next.CreatedAt = next.CreatedAt.Add(72 * time.Hour)
	p.Revisions = append(p.Revisions, next)
	if e := convertBranches(p.Revisions); e != nil {
		t.Fatal(e)
	}
	if p.Revisions[0].Branches[1].Branch != p.Revisions[1].Branches[1].Branch {
		t.Fatal("AI branch renamed on later edits")
	}
	p, _ = fixture()
	p.Revisions[0].Locales = p.Revisions[0].Locales[:1]
	if e := convertBranches(p.Revisions); e != nil || p.Revisions[0].Branches[0].Branch != "Default" {
		t.Fatal("single-language Chinese should use Default")
	}
	p, _ = fixture()
	p.Revisions[0].Locales[0].Title = " \t\n"
	if e := convertBranches(p.Revisions); e == nil {
		t.Fatal("accepted blank title")
	}
}

func TestBackupChecksumsAndLegacyScoreConversion(t *testing.T) {
	dir := t.TempDir()
	p, test := fixture()
	p.Drafts = nil
	rawProblem, _ := json.Marshal(p)
	old := legacyTestdata{TestDataRevision: test, Groups: []legacyGroup{{Group: test.Groups[0], ScoreWeight: 100, Cases: []legacyCase{{Case: test.Groups[0].Cases[0], Weight: 1}}}}}
	rawTest, _ := json.Marshal(old)
	escape := strings.NewReplacer("\\", "\\\\", "\t", "\\t", "\n", "\\n", "\r", "\\r")
	f, e := os.Create(filepath.Join(dir, "entities.tsv.gz"))
	if e != nil {
		t.Fatal(e)
	}
	gz := gzip.NewWriter(f)
	fmt.Fprintf(gz, "problem\tproblem\t%s\t%s\t2026-01-01\n", p.Problem.ID, escape.Replace(string(rawProblem)))
	fmt.Fprintf(gz, "problem\ttestdata\t%s\t%s\t2026-01-01\n", test.ID, escape.Replace(string(rawTest)))
	gz.Close()
	f.Close()
	content, _ := os.ReadFile(filepath.Join(dir, "entities.tsv.gz"))
	sum := fmt.Sprintf("%x", sha256.Sum256(content))
	if e = os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sum+"  ./entities.tsv.gz\n"), 0600); e != nil {
		t.Fatal(e)
	}
	archive, e := readArchive([]string{dir})
	if e != nil {
		t.Fatal(e)
	}
	if archive.Testdata[p.Problem.ID][0].Groups[0].Score != 100 {
		t.Fatal("legacy group score lost")
	}
	if _, e = readArchive([]string{dir, dir}); e == nil {
		t.Fatal("duplicate problems must fail")
	}
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(strings.Repeat("0", 64)+"  entities.tsv.gz\n"), 0600)
	if _, e = readArchive([]string{dir}); e == nil {
		t.Fatal("corrupt backup accepted")
	}
}
