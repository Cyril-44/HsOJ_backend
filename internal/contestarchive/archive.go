// Package contestarchive parses bounded ZIP uploads containing contest sources.
package contestarchive

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

const (
	MaxZIPBytes    int64 = 32 << 20
	MaxSources           = 1_000_000
	MaxSourceBytes int64 = 1 << 20
	// Each source may have a contestant directory and a per-problem directory,
	// plus one shared wrapper directory.
	maxEntries        = 3*MaxSources + 1
	maxPathBytes      = 4096
	maxWrapperDepth   = 8
	maxExpectedLabels = 16
)

const (
	ReasonTooLarge            = "archive_too_large"
	ReasonUnreadable          = "archive_unreadable"
	ReasonTooManyEntries      = "archive_too_many_entries"
	ReasonUnsupportedEntry    = "archive_unsupported_entry"
	ReasonUnsafePath          = "archive_unsafe_path"
	ReasonNoSources           = "archive_no_sources"
	ReasonInvalidLayout       = "archive_invalid_layout"
	ReasonInvalidContestant   = "archive_invalid_contestant"
	ReasonAmbiguousContestant = "archive_ambiguous_contestant"
	ReasonDuplicateSource     = "archive_duplicate_source"
)

var ErrInvalidArchive = errors.New("invalid contest source archive")

// ParseError describes why a contest source archive failed validation.
type ParseError struct {
	Reason   string
	Path     string
	Expected []string
	Message  string
}

func (e *ParseError) Error() string {
	return ErrInvalidArchive.Error() + ": " + e.Message
}

func (e *ParseError) Unwrap() error {
	return ErrInvalidArchive
}

// ProblemSpec describes a contest problem label and optional unambiguous aliases
// (such as problem slug or File IO filename stems).
type ProblemSpec struct {
	Label   string
	Aliases []string
}

type Source struct {
	Contestant string
	Label      string
	Code       string
}

type item struct {
	name string
	data []byte
}

// Parse reads source files from a ZIP archive using contest problem labels only.
func Parse(r io.ReaderAt, size int64, labels []string) ([]Source, error) {
	specs := make([]ProblemSpec, 0, len(labels))
	for _, label := range labels {
		specs = append(specs, ProblemSpec{Label: label})
	}
	return ParseProblems(r, size, specs)
}

// ParseProblems reads source files from a ZIP archive using primary problem labels
// and optional unambiguous aliases without extracting entries to disk.
func ParseProblems(r io.ReaderAt, size int64, specs []ProblemSpec) ([]Source, error) {
	if size < 0 || size > MaxZIPBytes {
		return nil, parseInvalid(ReasonTooLarge, "", nil, "archive exceeds %d byte limit", MaxZIPBytes)
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, parseInvalid(ReasonUnreadable, "", nil, "cannot read ZIP directory: %v", err)
	}
	if len(zr.File) > maxEntries {
		return nil, parseInvalid(ReasonTooManyEntries, "", nil, "archive has too many entries")
	}

	labelByFold := make(map[string]string, len(specs))
	for _, spec := range specs {
		if spec.Label == "" || !utf8.ValidString(spec.Label) {
			return nil, parseInvalid(ReasonInvalidLayout, "", nil, "invalid contest label")
		}
		key := strings.ToLower(spec.Label)
		if _, exists := labelByFold[key]; exists {
			return nil, parseInvalid(ReasonInvalidLayout, "", nil, "contest labels are ambiguous")
		}
		labelByFold[key] = spec.Label
	}

	aliasToLabel := make(map[string]string, len(labelByFold)*2)
	for fold, label := range labelByFold {
		aliasToLabel[fold] = label
	}
	ambiguousAlias := make(map[string]bool)
	for _, spec := range specs {
		for _, rawAlias := range spec.Aliases {
			alias := strings.TrimSpace(rawAlias)
			if alias == "" || !utf8.ValidString(alias) {
				continue
			}
			fold := strings.ToLower(alias)
			if _, isLabel := labelByFold[fold]; isLabel {
				continue
			}
			if ambiguousAlias[fold] {
				continue
			}
			if previous, exists := aliasToLabel[fold]; exists && previous != spec.Label {
				delete(aliasToLabel, fold)
				ambiguousAlias[fold] = true
				continue
			}
			aliasToLabel[fold] = spec.Label
		}
	}

	expectedLabels := make([]string, 0, min(len(specs), maxExpectedLabels))
	for _, spec := range specs {
		if len(expectedLabels) >= maxExpectedLabels {
			break
		}
		display := spec.Label
		for _, rawAlias := range spec.Aliases {
			alias := strings.TrimSpace(rawAlias)
			if alias == "" || len(alias) > 30 || strings.EqualFold(alias, spec.Label) {
				continue
			}
			if aliasToLabel[strings.ToLower(alias)] == spec.Label {
				display = fmt.Sprintf("%s (%s)", spec.Label, alias)
				break
			}
		}
		expectedLabels = append(expectedLabels, display)
	}

	items := make([]item, 0, len(zr.File))
	var total int64
	for _, f := range zr.File {
		name, directory, err := cleanName(f.Name)
		if err != nil {
			return nil, err
		}
		mode := f.Mode()
		if !mode.IsRegular() && !mode.IsDir() {
			return nil, parseInvalid(ReasonUnsupportedEntry, name, nil, "unsupported entry type: %s", name)
		}
		if directory || mode.IsDir() {
			continue
		}
		if !mode.IsRegular() {
			return nil, parseInvalid(ReasonUnsupportedEntry, name, nil, "unsupported entry type: %s", name)
		}
		isSource := strings.EqualFold(path.Ext(name), ".cpp")
		// A source above the per-file limit is intentionally skipped without
		// opening it. It is not part of the data budget for files we read.
		if isSource && f.UncompressedSize64 > uint64(MaxSourceBytes) {
			continue
		}
		if f.UncompressedSize64 > uint64(MaxZIPBytes) || total+int64(f.UncompressedSize64) > MaxZIPBytes {
			return nil, parseInvalid(ReasonTooLarge, name, nil, "archive uncompressed data exceeds %d byte limit", MaxZIPBytes)
		}
		total += int64(f.UncompressedSize64)
		if ignored(name) || !isSource {
			continue
		}
		if len(items) >= MaxSources {
			return nil, parseInvalid(ReasonTooManyEntries, name, nil, "archive has more than %d sources", MaxSources)
		}
		reader, err := f.Open()
		if err != nil {
			return nil, parseInvalid(ReasonUnreadable, name, nil, "cannot open %s: %v", name, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(reader, MaxSourceBytes+1))
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil || uint64(len(data)) != f.UncompressedSize64 {
			return nil, parseInvalid(ReasonUnreadable, name, nil, "cannot read source %s", name)
		}
		items = append(items, item{name: name, data: data})
	}

	if len(items) == 0 {
		return nil, parseInvalid(ReasonNoSources, "", expectedLabels, "archive contains no eligible C++ sources")
	}

	parsed, bestUnmatched := mapArchive(items, aliasToLabel, "")
	if len(parsed) != len(items) {
		bestCount := len(parsed)
		prefix := ""
		for depth := 0; depth < maxWrapperDepth; depth++ {
			next := nextCommonPrefix(items, prefix)
			if next == "" {
				break
			}
			if prefix == "" {
				prefix = next
			} else {
				prefix += "/" + next
			}
			wrapped, unmatched := mapArchive(items, aliasToLabel, prefix)
			if len(wrapped) == len(items) {
				parsed = wrapped
				bestUnmatched = ""
				break
			}
			if len(wrapped) >= bestCount && unmatched != "" {
				bestCount = len(wrapped)
				bestUnmatched = unmatched
			}
		}
	}
	if len(items) != len(parsed) {
		return nil, parseInvalid(ReasonInvalidLayout, bestUnmatched, expectedLabels, "source paths must match contestant/label.cpp or contestant/label/label.cpp")
	}

	out := make([]Source, 0, len(parsed))
	seen := make(map[string]struct{}, len(parsed))
	contestantNames := make(map[string]string)
	for _, source := range parsed {
		if utf8.RuneCountInString(source.Contestant) > 120 || strings.TrimFunc(source.Contestant, unicode.IsSpace) == "" {
			return nil, parseInvalid(ReasonInvalidContestant, source.Contestant, nil, "invalid contestant name")
		}
		foldedContestant := strings.ToLower(source.Contestant)
		if previous, exists := contestantNames[foldedContestant]; exists && previous != source.Contestant {
			return nil, parseInvalid(ReasonAmbiguousContestant, source.Contestant, nil, "contestant names differ only by case")
		}
		contestantNames[foldedContestant] = source.Contestant
		key := foldedContestant + "\x00" + strings.ToLower(source.Label)
		if _, ok := seen[key]; ok {
			return nil, parseInvalid(ReasonDuplicateSource, source.Contestant+"/"+source.Label, nil, "duplicate contestant/label source")
		}
		seen[key] = struct{}{}
		out = append(out, source)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Contestant != out[j].Contestant {
			return out[i].Contestant < out[j].Contestant
		}
		return out[i].Label < out[j].Label
	})
	return out, nil
}

func mapArchive(items []item, aliasToLabel map[string]string, prefix string) ([]Source, string) {
	var out []Source
	firstUnmatched := ""
	for _, it := range items {
		name := it.name
		if prefix != "" {
			if !strings.HasPrefix(name, prefix+"/") {
				if firstUnmatched == "" {
					firstUnmatched = name
				}
				continue
			}
			name = strings.TrimPrefix(name, prefix+"/")
		}
		parts := strings.Split(name, "/")
		if len(parts) != 2 && len(parts) != 3 {
			if firstUnmatched == "" {
				firstUnmatched = name
			}
			continue
		}
		contestant := parts[0]
		base := strings.TrimSuffix(parts[len(parts)-1], path.Ext(parts[len(parts)-1]))
		label, ok := aliasToLabel[strings.ToLower(base)]
		if !ok {
			if firstUnmatched == "" {
				firstUnmatched = name
			}
			continue
		}
		if len(parts) == 3 && !strings.EqualFold(parts[1], base) && aliasToLabel[strings.ToLower(parts[1])] != label {
			if firstUnmatched == "" {
				firstUnmatched = name
			}
			continue
		}
		out = append(out, Source{Contestant: contestant, Label: label, Code: string(it.data)})
	}
	return out, firstUnmatched
}

func nextCommonPrefix(items []item, prefix string) string {
	if len(items) == 0 {
		return ""
	}
	var candidate string
	for i, it := range items {
		name := it.name
		if prefix != "" {
			if !strings.HasPrefix(name, prefix+"/") {
				return ""
			}
			name = strings.TrimPrefix(name, prefix+"/")
		}
		parts := strings.Split(name, "/")
		if len(parts) < 3 {
			return ""
		}
		if i == 0 {
			candidate = parts[0]
		} else if parts[0] != candidate {
			return ""
		}
	}
	return candidate
}

func decodeEntryName(raw string) (string, bool) {
	if utf8.ValidString(raw) {
		return raw, true
	}
	decoded, err := simplifiedchinese.GB18030.NewDecoder().String(raw)
	if err != nil || !utf8.ValidString(decoded) || strings.ContainsRune(decoded, utf8.RuneError) {
		return "", false
	}
	return decoded, true
}

func cleanName(raw string) (string, bool, error) {
	if len(raw) == 0 || len(raw) > maxPathBytes {
		return "", false, parseInvalid(ReasonUnsafePath, "", nil, "invalid archive path")
	}
	name, ok := decodeEntryName(raw)
	if !ok || len(name) == 0 || len(name) > maxPathBytes {
		return "", false, parseInvalid(ReasonUnsafePath, "", nil, "invalid archive path")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", false, parseInvalid(ReasonUnsafePath, name, nil, "control character in archive path")
		}
	}
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(name, "/") || (len(name) >= 2 && ((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z')) && name[1] == ':') {
		return "", false, parseInvalid(ReasonUnsafePath, name, nil, "absolute archive path")
	}
	directory := strings.HasSuffix(name, "/")
	trimmed := strings.TrimSuffix(name, "/")
	for _, part := range strings.Split(trimmed, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false, parseInvalid(ReasonUnsafePath, trimmed, nil, "unsafe archive path")
		}
	}
	return trimmed, directory, nil
}

func ignored(name string) bool {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		if part == "__MACOSX" || part == ".DS_Store" || strings.HasPrefix(part, "._") {
			return true
		}
		if i == len(parts)-1 && (strings.EqualFold(part, "thumbs.db") || strings.EqualFold(part, "desktop.ini")) {
			return true
		}
	}
	return false
}

func parseInvalid(reason, entryPath string, expected []string, format string, args ...any) error {
	return &ParseError{
		Reason:   reason,
		Path:     entryPath,
		Expected: expected,
		Message:  fmt.Sprintf(format, args...),
	}
}
