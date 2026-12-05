package contestarchive

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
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
		h := &zip.FileHeader{Name: entry.name}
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
	for _, body := range []string{"", strings.Repeat("x", int(MaxSourceBytes+1))} {
		got, err = parse(t, makeZIP(t, []zipEntry{{"Ada/A.cpp", body, 0}}), "A")
		if !errors.Is(err, ErrInvalidArchive) || got != nil {
			t.Fatalf("got %#v, %v", got, err)
		}
	}
}

func TestParseRejectsEmptyAndInvalidContestantNames(t *testing.T) {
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
	got, err := parse(t, makeZIP(t, []zipEntry{{"Ada/A.cpp", "a", 0}, {"ada/B.cpp", "b", 0}}), "A", "B")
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
	tooMany := make([]zipEntry, MaxSources+1)
	for i := range tooMany {
		tooMany[i] = zipEntry{fmt.Sprintf("u%d/A.cpp", i), "x", 0}
	}
	got, err = parse(t, makeZIP(t, tooMany), "A")
	if !errors.Is(err, ErrInvalidArchive) || got != nil {
		t.Fatalf("got %#v, %v", got, err)
	}
	if _, err = Parse(makeZIP(t, []zipEntry{{"Ada/A.cpp", "x", 0}}), MaxZIPBytes+1, []string{"A"}); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("expected archive size rejection, got %v", err)
	}
}
