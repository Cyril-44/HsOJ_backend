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
	for _, name := range []string{"../Ada/A.cpp", "/Ada/A.cpp", `C:\\Ada\\A.cpp`, "Ada/../A.cpp", "Ada/nope.cpp"} {
		t.Run(name, func(t *testing.T) {
			got, err := parse(t, makeZIP(t, []zipEntry{{name, "x", 0}}), "A")
			if !errors.Is(err, ErrInvalidArchive) || got != nil {
				t.Fatalf("got %#v, %v", got, err)
			}
		})
	}
	r := makeZIP(t, []zipEntry{{"Ada/A.cpp", "one", 0}, {"ada/a.CPP", "two", 0}})
	got, err := parse(t, r, "A")
	if !errors.Is(err, ErrInvalidArchive) || got != nil {
		t.Fatalf("got %#v, %v", got, err)
	}
}

func TestParseRejectsSpecialEntryAndSourceLimits(t *testing.T) {
	got, err := parse(t, makeZIP(t, []zipEntry{{"Ada/A.cpp", "target", fs.ModeSymlink | 0o777}}), "A")
	if !errors.Is(err, ErrInvalidArchive) || got != nil {
		t.Fatalf("got %#v, %v", got, err)
	}
	got, err = parse(t, makeZIP(t, []zipEntry{{"Ada/", "", fs.ModeSymlink | 0o777}}), "A")
	if !errors.Is(err, ErrInvalidArchive) || got != nil {
		t.Fatalf("directory-named symlink accepted: %#v, %v", got, err)
	}
	for _, body := range []string{strings.Repeat("x", int(MaxSourceBytes+1))} {
		got, err = parse(t, makeZIP(t, []zipEntry{{"Ada/A.cpp", body, 0}}), "A")
		if !errors.Is(err, ErrInvalidArchive) || got != nil {
			t.Fatalf("got %#v, %v", got, err)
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
		got, err := parse(t, makeZIP(t, entries), "A")
		if !errors.Is(err, ErrInvalidArchive) || got != nil {
			t.Fatalf("got %#v, %v", got, err)
		}
	}
	got, err = parse(t, makeZIP(t, []zipEntry{{"Ada/A.cpp", "a", 0}, {"ada/B.cpp", "b", 0}}), "A", "B")
	if !errors.Is(err, ErrInvalidArchive) || got != nil {
		t.Fatalf("case-ambiguous contestant names accepted: %#v, %v", got, err)
	}
}

func TestParseRejectsLimitsAndNeverReturnsPartialSources(t *testing.T) {
	entries := []zipEntry{{"Ada/A.cpp", "ok", 0}, {"Bob/unknown.cpp", "bad", 0}}
	got, err := parse(t, makeZIP(t, entries), "A")
	if !errors.Is(err, ErrInvalidArchive) || got != nil {
		t.Fatalf("got partial %#v, %v", got, err)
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
	oversized := strings.Repeat("x", int(MaxZIPBytes+1))
	r := makeZIP(t, []zipEntry{
		{"outer/Ada/A.cpp", "", 0},
		{"different/Bob/not-a-problem.cpp", oversized, 0},
		{"outer/Bea/A.cpp", "int main(){}", 0},
	})
	got, err := Parse(r, r.Size(), []string{"A"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Contestant != "Ada" || got[0].Code != "" || got[1].Contestant != "Bea" {
		t.Fatalf("kept sources or wrapper resolution are wrong: %+v", got)
	}

	noSources := makeZIP(t, []zipEntry{{"Ada/A.cpp", oversized, 0}})
	_, err = Parse(noSources, noSources.Size(), []string{"A"})
	var parseErr *ParseError
	if !errors.As(err, &parseErr) || parseErr.Reason != ReasonNoSources {
		t.Fatalf("oversized-only archive should have no judgeable sources, got %v", err)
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
	got, err := Parse(makeRawNameZIP(t, entries), makeRawNameZIP(t, entries).Size(), []string{"A", "B"})
	if err != nil {
		t.Fatal(err)
	}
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
	got, err := ParseProblems(r, r.Size(), specs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Label != "A" || got[1].Label != "B" || got[2].Label != "A" {
		t.Fatalf("unexpected alias resolution: %+v", got)
	}

	ambiguous := makeZIP(t, []zipEntry{{"Alice/shared.cpp", "bad", 0}})
	_, err = ParseProblems(ambiguous, ambiguous.Size(), specs)
	var pe *ParseError
	if !errors.As(err, &pe) || pe.Reason != ReasonInvalidLayout {
		t.Fatalf("expected ReasonInvalidLayout for ambiguous alias, got %v", err)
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

	assertReason("layout", makeZIP(t, []zipEntry{{"outer/Alice/unknown.cpp", "x", 0}}), ReasonInvalidLayout, "Alice/unknown.cpp")
	assertReason("no_sources", makeZIP(t, []zipEntry{{"README.txt", "hi", 0}}), ReasonNoSources, "")
	assertReason("duplicate", makeZIP(t, []zipEntry{{"Alice/A.cpp", "1", 0}, {"Alice/a/a.cpp", "2", 0}}), ReasonDuplicateSource, "A")

	notZIP := bytes.NewReader([]byte("not a zip archive"))
	assertReason("unreadable", notZIP, ReasonUnreadable, "")
}
