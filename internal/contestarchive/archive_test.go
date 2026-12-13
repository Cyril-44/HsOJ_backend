package contestarchive

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

type zipEntry struct {
	name, body string
	mode       fs.FileMode
}

func makeZIP(t *testing.T, entries []zipEntry) *bytes.Reader {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, entry := range entries {
		h := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		if entry.mode != 0 {
			h.SetMode(entry.mode)
		}
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(buf.Bytes())
}

func parse(t *testing.T, r *bytes.Reader, labels ...string) ([]Source, error) {
	t.Helper()
	result, err := Parse(r, r.Size(), labels)
	return result.Sources, err
}
func parseFull(t *testing.T, r *bytes.Reader, labels ...string) (Result, error) {
	t.Helper()
	return Parse(r, r.Size(), labels)
}

func TestParseLayoutsAndOrdering(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []zipEntry
	}{
		{"direct", []zipEntry{{"Zoë/A.cpp", "z", 0}, {"Ada/A/A.cpp", "a", 0}}},
		{"outer", []zipEntry{{"bundle/Zoë/A.cpp", "z", 0}, {"bundle/Ada/B/B.cpp", "b", 0}}},
		{"outer mixed depth", []zipEntry{{"bundle/A/A.cpp", "a", 0}, {"bundle/B/B/B.cpp", "b", 0}}},
		{"single nested contestant", []zipEntry{{"Ada/A/A.cpp", "a", 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parse(t, makeZIP(t, tc.entries), "A", "B")
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.entries) {
				t.Fatalf("got %d sources", len(got))
			}
			for i := 1; i < len(got); i++ {
				if got[i-1].Contestant > got[i].Contestant {
					t.Fatalf("not sorted: %#v", got)
				}
			}
		})
	}
}

func TestParseIgnoresNonSourcesAndMacOSFiles(t *testing.T) {
	r := makeZIP(t, []zipEntry{{"Ada/A.cpp", "code", 0}, {"README.txt", "notes", 0}, {".DS_Store", "x", 0}, {"__MACOSX/A.cpp", "x", 0}})
	got, err := parse(t, r, "A")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Code != "code" {
		t.Fatalf("unexpected sources: %#v", got)
	}
}

func TestParseRejectsUnsafeUnknownAndDuplicatePaths(t *testing.T) {
	for _, name := range []string{"../Ada/A.cpp", "/Ada/A.cpp", `C:\\Ada\\A.cpp`, "Ada/../A.cpp"} {
		t.Run(name, func(t *testing.T) {
			got, err := parse(t, makeZIP(t, []zipEntry{{name, "x", 0}}), "A")
			if !errors.Is(err, ErrInvalidArchive) || got != nil {
				t.Fatalf("got %#v, %v", got, err)
			}
		})
	}
	r := makeZIP(t, []zipEntry{{"Ada/A.cpp", "one", 0}, {"Ada/a.CPP", "two", 0}})
	full, err := parseFull(t, r, "A")
	if err != nil || len(full.Skipped) != 2 || full.Skipped[0].Reason != SkipDuplicateSource || full.Skipped[1].Reason != SkipDuplicateSource {
		t.Fatalf("duplicates should be skipped together: %#v, %v", full, err)
	}
}

func TestParseRejectsSpecialEntryAndSourceLimits(t *testing.T) {
	full, err := parseFull(t, makeZIP(t, []zipEntry{{"Ada/A.cpp", "target", fs.ModeSymlink | 0o777}}), "A")
	if err != nil || len(full.Skipped) != 1 || full.Skipped[0].Reason != SkipUnsupportedFile {
		t.Fatalf("special entry should be skipped: %#v, %v", full, err)
	}
	got, err := parse(t, makeZIP(t, []zipEntry{{"Ada/", "", fs.ModeSymlink | 0o777}}), "A")
	if !errors.Is(err, ErrInvalidArchive) || got != nil {
		t.Fatalf("directory-named symlink accepted: %#v, %v", got, err)
	}
	for _, body := range []string{strings.Repeat("x", int(MaxSourceBytes+1))} {
		full, err = parseFull(t, makeZIP(t, []zipEntry{{"Ada/A.cpp", body, 0}}), "A")
		if err != nil || len(full.Skipped) != 1 || full.Skipped[0].Reason != SkipSourceTooLarge {
			t.Fatalf("oversized source should be skipped: %#v, %v", full, err)
		}
	}
}

func TestParseAllowsEmptySourcesAndRejectsInvalidContestantNames(t *testing.T) {
	got, err := parse(t, makeZIP(t, []zipEntry{{"Ada/A.cpp", "", 0}}), "A")
	if err != nil || len(got) != 1 || got[0].Code != "" {
		t.Fatalf("empty source should be preserved: %#v, %v", got, err)
	}
	for _, entries := range [][]zipEntry{
		{{"README.txt", "notes", 0}},
		{{"   /A.cpp", "x", 0}},
		{{strings.Repeat("a", 121) + "/A.cpp", "x", 0}},
	} {
		full, err := parseFull(t, makeZIP(t, entries), "A")
		if err != nil || len(full.Skipped) == 0 {
			t.Fatalf("all skipped files should be returned: %#v, %v", full, err)
		}
	}
	full, err := parseFull(t, makeZIP(t, []zipEntry{{"Ada/A.cpp", "a", 0}, {"ada/B.cpp", "b", 0}}), "A", "B")
	if err != nil || len(full.Skipped) != 2 || full.Skipped[0].Reason != SkipAmbiguousContestant || full.Skipped[1].Reason != SkipAmbiguousContestant {
		t.Fatalf("case-ambiguous contestant names should all be skipped: %#v, %v", full, err)
	}
}

func TestParseRejectsLimitsAndNeverReturnsPartialSources(t *testing.T) {
	entries := []zipEntry{{"Ada/A.cpp", "ok", 0}, {"Bob/unknown.cpp", "bad", 0}}
	full, err := parseFull(t, makeZIP(t, entries), "A")
	if err != nil || len(full.Sources) != 1 || len(full.Skipped) != 1 || full.Skipped[0].Reason != SkipUnmatchedProblem {
		t.Fatalf("unmatched source should be logged with mapped source: %#v, %v", full, err)
	}
	if _, err = Parse(makeZIP(t, []zipEntry{{"Ada/A.cpp", "x", 0}}), MaxZIPBytes+1, []string{"A"}); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("expected archive size rejection, got %v", err)
	}
}

func TestParseAcceptsMoreThanPreviousSourceAndEntryLimits(t *testing.T) {
	// Include a shared wrapper directory and one directory per contestant so
	// directory records count toward ZIP entries as they do in normal uploads.
	const sourceCount = 2600
	entries := make([]zipEntry, 0, 1+sourceCount*2)
	entries = append(entries, zipEntry{"bundle/", "", fs.ModeDir | 0o755})
	for i := 0; i < sourceCount; i++ {
		contestant := fmt.Sprintf("u%d", i)
		entries = append(entries,
			zipEntry{"bundle/" + contestant + "/", "", fs.ModeDir | 0o755},
			zipEntry{"bundle/" + contestant + "/A.cpp", "x", 0},
		)
	}
	if len(entries) <= 5000 {
		t.Fatalf("fixture should exceed the previous ZIP entry limit: %d", len(entries))
	}
	got, err := parse(t, makeZIP(t, entries), "A")
	if err != nil {
		t.Fatalf("accepted source archive rejected: %v", err)
	}
	if len(got) != sourceCount {
		t.Fatalf("parsed %d sources, want %d", len(got), sourceCount)
	}
}

func TestParseSkipsOversizedSourcesBeforeLayoutResolution(t *testing.T) {
	// Exceed both the per-source and expanded-archive limits while remaining
	// highly compressible, proving skipped sources are never expanded/budgeted.
	limits := Limits{MaxZIPBytes: 4 << 20, MaxSourceBytes: MaxSourceBytes, MaxSources: MaxSources}
	oversized := strings.Repeat("x", int(limits.MaxZIPBytes+1))
	r := makeZIP(t, []zipEntry{
		{"outer/Ada/A.cpp", "", 0},
		{"different/Bob/not-a-problem.cpp", oversized, 0},
		{"outer/Bea/A.cpp", "int main(){}", 0},
	})
	parsed, err := ParseProblemsWithLimits(r, r.Size(), []ProblemSpec{{Label: "A"}}, limits.MaxZIPBytes, limits)
	if err != nil {
		t.Fatal(err)
	}
	got := parsed.Sources
	if len(got) != 2 || got[0].Contestant != "Ada" || got[0].Code != "" || got[1].Contestant != "Bea" {
		t.Fatalf("kept sources or wrapper resolution are wrong: %+v", got)
	}

	noSources := makeZIP(t, []zipEntry{{"Ada/A.cpp", oversized, 0}})
	parsed, err = ParseProblemsWithLimits(noSources, noSources.Size(), []ProblemSpec{{Label: "A"}}, limits.MaxZIPBytes, limits)
	if err != nil || len(parsed.Skipped) != 1 || parsed.Skipped[0].Reason != SkipSourceTooLarge {
		t.Fatalf("oversized-only archive should report skip, got %+v, %v", parsed, err)
	}
}

func TestParseToleratesInterleavedBadFilesAndWrapperStrays(t *testing.T) {
	entries := []zipEntry{
		{"bundle/Alice/A.cpp", "a", 0},
		{"answers/AH-0200/.cpp", "bad", 0},
		{"bundle/README.txt", "notes", 0},
		{"outside/unknown.cpp", "bad", 0},
		{"bundle/Bob/B.cpp", "b", 0},
		{"bundle/Cara/A.cpp", "c", 0},
		{"bundle/Ed/unknown.cpp", "bad", 0},
		{"bundle/Dan/other/no.cpp", "bad", 0},
	}
	r := makeZIP(t, entries)
	got, err := parseFull(t, r, "A", "B")
	if err != nil || len(got.Sources) != 3 || len(got.Skipped) != 5 {
		t.Fatalf("unexpected tolerant parse: %+v, %v", got, err)
	}
	wantPaths := []string{"answers/AH-0200/.cpp", "bundle/README.txt", "outside/unknown.cpp", "bundle/Ed/unknown.cpp", "bundle/Dan/other/no.cpp"}
	for i, path := range wantPaths {
		if got.Skipped[i].Path != path {
			t.Fatalf("skip order/path mismatch: %+v", got.Skipped)
		}
	}
}

func TestParseSelectedExpandedBudgetAndTrulyEmpty(t *testing.T) {
	limits := Limits{MaxZIPBytes: 32 << 20, MaxSourceBytes: MaxSourceBytes, MaxSources: MaxSources}
	body := strings.Repeat("x", int(MaxSourceBytes))
	entries := make([]zipEntry, 33)
	for i := range entries {
		entries[i] = zipEntry{fmt.Sprintf("u%d/A.cpp", i), body, 0}
	}
	r := makeZIP(t, entries)
	result, err := ParseProblemsWithLimits(r, r.Size(), []ProblemSpec{{Label: "A"}}, limits.MaxZIPBytes, limits)
	if !errors.Is(err, ErrInvalidArchive) || result.Sources != nil {
		t.Fatalf("selected aggregate budget should reject atomically: %+v, %v", result, err)
	}
	dirs := makeZIP(t, []zipEntry{{"folder/", "", fs.ModeDir | 0o755}})
	if _, err = Parse(dirs, dirs.Size(), []string{"A"}); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("directory-only archive must fail: %v", err)
	}
}

func TestParseWithCustomLimits(t *testing.T) {
	custom := Limits{MaxZIPBytes: 2048, MaxSourceBytes: 64, MaxSources: 2}
	small := makeZIP(t, []zipEntry{
		{"u1/A.cpp", "int main(){}", 0},
		{"u2/A.cpp", strings.Repeat("x", 65), 0},
	})
	res, err := ParseProblemsWithLimits(small, small.Size(), []ProblemSpec{{Label: "A"}}, 2048, custom)
	if err != nil || len(res.Sources) != 1 || len(res.Skipped) != 1 || res.Skipped[0].Reason != SkipSourceTooLarge {
		t.Fatalf("custom per-source limit unexpected: res=%+v err=%v", res, err)
	}
	tooMany := makeZIP(t, []zipEntry{
		{"u1/A.cpp", "a", 0},
		{"u2/A.cpp", "b", 0},
		{"u3/A.cpp", "c", 0},
	})
	if _, err := ParseProblemsWithLimits(tooMany, tooMany.Size(), []ProblemSpec{{Label: "A"}}, 2048, custom); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("custom MaxSources should reject >2 sources: %v", err)
	}
}

func makeRawNameZIP(t *testing.T, entries []zipEntry) *bytes.Reader {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, entry := range entries {
		h := &zip.FileHeader{Name: entry.name, NonUTF8: true}
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(buf.Bytes())
}

func toGBK(t *testing.T, value string) string {
	t.Helper()
	encoded, err := simplifiedchinese.GB18030.NewEncoder().String(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestParseGBKMultiWrapperAndIgnoredMetadata(t *testing.T) {
	entries := []zipEntry{
		{toGBK(t, "模拟赛/源码/张三/A.cpp"), "a", 0},
		{toGBK(t, "模拟赛/源码/李四/B/B.cpp"), "b", 0},
		{toGBK(t, "模拟赛/源码/张三/._A.cpp"), "meta", 0},
		{toGBK(t, "模拟赛/源码/Thumbs.db"), "thumb", 0},
	}
	r := makeRawNameZIP(t, entries)
	parsed, err := Parse(r, r.Size(), []string{"A", "B"})
	if err != nil {
		t.Fatal(err)
	}
	got := parsed.Sources
	if len(got) != 2 {
		t.Fatalf("expected 2 sources, got %+v", got)
	}
	if got[0].Contestant != "张三" || got[0].Label != "A" || got[1].Contestant != "李四" || got[1].Label != "B" {
		t.Fatalf("unexpected decoded sources: %+v", got)
	}
}

func TestParseProblemsAliasesAndCollisions(t *testing.T) {
	specs := []ProblemSpec{
		{Label: "A", Aliases: []string{"color", "shared", "problem-a"}},
		{Label: "B", Aliases: []string{"tree", "shared", "problem-b"}},
	}
	r := makeZIP(t, []zipEntry{
		{"NOIP/src/Alice/A/color.cpp", "ac", 0},
		{"NOIP/src/Bob/tree/tree.cpp", "bc", 0},
		{"NOIP/src/Carol/problem-a.cpp", "cc", 0},
	})
	parsed, err := ParseProblems(r, r.Size(), specs)
	if err != nil {
		t.Fatal(err)
	}
	got := parsed.Sources
	if len(got) != 3 || got[0].Label != "A" || got[1].Label != "B" || got[2].Label != "A" {
		t.Fatalf("unexpected alias resolution: %+v", got)
	}

	ambiguous := makeZIP(t, []zipEntry{{"Alice/shared.cpp", "bad", 0}})
	parsed, err = ParseProblems(ambiguous, ambiguous.Size(), specs)
	var pe *ParseError
	_ = pe
	if err != nil || len(parsed.Skipped) != 1 || parsed.Skipped[0].Reason != SkipUnmatchedProblem {
		t.Fatalf("expected unmatched ambiguous alias, got %+v / %v", parsed, err)
	}
}

func TestParseErrorDetails(t *testing.T) {
	assertReason := func(name string, r *bytes.Reader, reason, pathSubstr string) {
		t.Helper()
		_, err := ParseProblems(r, r.Size(), []ProblemSpec{{Label: "A", Aliases: []string{"alpha"}}, {Label: "B"}})
		var pe *ParseError
		if !errors.Is(err, ErrInvalidArchive) || !errors.As(err, &pe) {
			t.Fatalf("%s: expected *ParseError, got %v", name, err)
		}
		if pe.Reason != reason {
			t.Fatalf("%s: expected reason %q, got %q (%v)", name, reason, pe.Reason, pe)
		}
		if pathSubstr != "" && !strings.Contains(pe.Path, pathSubstr) {
			t.Fatalf("%s: expected path containing %q, got %q", name, pathSubstr, pe.Path)
		}
	}

	for _, entries := range [][]zipEntry{{{"outer/Alice/unknown.cpp", "x", 0}}, {{"README.txt", "hi", 0}}, {{"Alice/A.cpp", "1", 0}, {"Alice/a/a.cpp", "2", 0}}} {
		r := makeZIP(t, entries)
		result, err := ParseProblems(r, r.Size(), []ProblemSpec{{Label: "A", Aliases: []string{"alpha"}}, {Label: "B"}})
		if err != nil || len(result.Skipped) == 0 {
			t.Fatalf("expected skipped entries for %+v: %+v, %v", entries, result, err)
		}
	}

	notZIP := bytes.NewReader([]byte("not a zip archive"))
	assertReason("unreadable", notZIP, ReasonUnreadable, "")
}

func TestParsePreservesConfiguredOrderCasingAndLooseStitching(t *testing.T) {
	specs := []ProblemSpec{
		{Label: "tree", Aliases: []string{"p-tree"}},
		{Label: "Apple", Aliases: []string{"p-apple"}},
		{Label: "bag", Aliases: []string{"p-bag"}},
	}
	part1 := makeZIP(t, []zipEntry{
		{"Room1/Alice/bag.cpp", "bag1", 0},
		{"Room1/Alice/TREE.cpp", "tree1", 0},
	})
	res1, err := ParseProblems(part1, part1.Size(), specs)
	if err != nil {
		t.Fatal(err)
	}
	if len(res1.Sources) != 2 || res1.Sources[0].Label != "tree" || res1.Sources[1].Label != "bag" {
		t.Fatalf("sources did not preserve configured order & casing: %+v", res1.Sources)
	}

	res2, err := ParseEntries([]LooseEntry{
		{Path: "Alice/apple.cpp", Data: []byte("apple1")},
		{Path: "Alice/bag.cpp", Data: []byte("bag2-patched")},
		{Path: "Bob/p-tree.cpp", Data: []byte("bob-tree")},
		{Path: "Bob/notes.txt", Data: []byte("ignored note")},
	}, specs)
	if err != nil {
		t.Fatal(err)
	}

	merged, err := MergeResults([]Result{res1, res2}, specs)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Sources) != 4 || len(merged.Skipped) != 1 {
		t.Fatalf("unexpected merged result: %+v", merged)
	}
	want := []Source{
		{Contestant: "Alice", Label: "tree", Code: "tree1"},
		{Contestant: "Alice", Label: "Apple", Code: "apple1"},
		{Contestant: "Alice", Label: "bag", Code: "bag2-patched"},
		{Contestant: "Bob", Label: "tree", Code: "bob-tree"},
	}
	for i, w := range want {
		if merged.Sources[i] != w {
			t.Fatalf("merged[%d] = %+v, want %+v", i, merged.Sources[i], w)
		}
	}
}

func TestCumulativeSourceBudgetIsEnforcedBeforeMaterialization(t *testing.T) {
	specs := []ProblemSpec{{Label: "A"}}
	archive := makeZIP(t, []zipEntry{{"Alice/A.cpp", "12345", 0}})
	_, err := ParseProblemsWithBudget(archive, archive.Size(), specs, 4)
	assertBatchSourceLimit(t, err)

	_, err = ParseEntriesWithBudget([]LooseEntry{{Path: "Alice/A.cpp", Data: []byte("12345")}}, specs, 4)
	assertBatchSourceLimit(t, err)

	parts := []Result{
		{Sources: []Source{{Contestant: "Alice", Label: "A", Code: "123"}}},
		// This later value overrides the prior key, but both decoded contents
		// count against the batch preparation memory budget.
		{Sources: []Source{{Contestant: "Alice", Label: "A", Code: "456"}}},
	}
	_, err = MergeResultsWithBudget(parts, specs, 5)
	assertBatchSourceLimit(t, err)

	if _, err := MergeResultsWithBudget(parts, specs, 6); err != nil {
		t.Fatalf("budget equal to cumulative bytes should pass: %v", err)
	}
}

func assertBatchSourceLimit(t *testing.T, err error) {
	t.Helper()
	var parseErr *ParseError
	if !errors.Is(err, ErrInvalidArchive) || !errors.Is(err, ErrBatchSourceLimit) || !errors.As(err, &parseErr) || parseErr.Reason != ReasonBatchSourceLimit {
		t.Fatalf("expected batch source limit parse error, got %v", err)
	}
}
