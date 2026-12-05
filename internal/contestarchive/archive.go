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
)

const (
	MaxZIPBytes    int64 = 32 << 20
	MaxSources           = 500
	MaxSourceBytes int64 = 1 << 20
	maxEntries           = 5000
	maxPathBytes         = 4096
)

var ErrInvalidArchive = errors.New("invalid contest source archive")

type Source struct {
	Contestant string
	Label      string
	Code       string
}

type item struct {
	name string
	data []byte
}

// Parse reads source files from a ZIP archive without extracting entries to disk.
func Parse(r io.ReaderAt, size int64, labels []string) ([]Source, error) {
	if size < 0 || size > MaxZIPBytes {
		return nil, invalid("archive exceeds %d byte limit", MaxZIPBytes)
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, invalid("cannot read ZIP directory: %v", err)
	}
	if len(zr.File) > maxEntries {
		return nil, invalid("archive has too many entries")
	}
	labelByFold := make(map[string]string, len(labels))
	for _, label := range labels {
		if label == "" || !utf8.ValidString(label) {
			return nil, invalid("invalid contest label")
		}
		key := strings.ToLower(label)
		if _, exists := labelByFold[key]; exists {
			return nil, invalid("contest labels are ambiguous")
		}
		labelByFold[key] = label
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
			return nil, invalid("unsupported entry type: %s", name)
		}
		if directory || mode.IsDir() {
			continue
		}
		if !mode.IsRegular() {
			return nil, invalid("unsupported entry type: %s", name)
		}
		if f.UncompressedSize64 > uint64(MaxZIPBytes) || total+int64(f.UncompressedSize64) > MaxZIPBytes {
			return nil, invalid("archive uncompressed data exceeds %d byte limit", MaxZIPBytes)
		}
		total += int64(f.UncompressedSize64)
		if ignored(name) {
			continue
		}
		if !strings.EqualFold(path.Ext(name), ".cpp") {
			continue
		}
		if f.UncompressedSize64 == 0 || f.UncompressedSize64 > uint64(MaxSourceBytes) {
			return nil, invalid("source %s must be between 1 byte and %d bytes", name, MaxSourceBytes)
		}
		if len(items) >= MaxSources {
			return nil, invalid("archive has more than %d sources", MaxSources)
		}
		reader, err := f.Open()
		if err != nil {
			return nil, invalid("cannot open %s: %v", name, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(reader, MaxSourceBytes+1))
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil || uint64(len(data)) != f.UncompressedSize64 {
			return nil, invalid("cannot read source %s", name)
		}
		items = append(items, item{name: name, data: data})
	}

	parsed := mapArchive(items, labelByFold, "")
	if len(parsed) != len(items) && len(items) != 0 {
		prefix := commonPrefix(items)
		if prefix != "" {
			wrapped := mapArchive(items, labelByFold, prefix)
			if len(wrapped) == len(items) {
				parsed = wrapped
			}
		}
	}
	if len(items) == 0 {
		return nil, invalid("archive contains no C++ sources")
	}
	if len(items) != len(parsed) {
		return nil, invalid("source paths must match contestant/label.cpp or contestant/label/label.cpp")
	}
	out := make([]Source, 0, len(parsed))
	seen := make(map[string]struct{}, len(parsed))
	contestantNames := make(map[string]string)
	for _, source := range parsed {
		if utf8.RuneCountInString(source.Contestant) > 120 || strings.TrimFunc(source.Contestant, unicode.IsSpace) == "" {
			return nil, invalid("invalid contestant name")
		}
		foldedContestant := strings.ToLower(source.Contestant)
		if previous, exists := contestantNames[foldedContestant]; exists && previous != source.Contestant {
			return nil, invalid("contestant names differ only by case")
		}
		contestantNames[foldedContestant] = source.Contestant
		key := foldedContestant + "\x00" + strings.ToLower(source.Label)
		if _, ok := seen[key]; ok {
			return nil, invalid("duplicate contestant/label source")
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

func mapArchive(items []item, labels map[string]string, prefix string) []Source {
	var out []Source
	for _, it := range items {
		name := it.name
		if prefix != "" {
			if !strings.HasPrefix(name, prefix+"/") {
				continue
			}
			name = strings.TrimPrefix(name, prefix+"/")
		}
		parts := strings.Split(name, "/")
		if len(parts) != 2 && len(parts) != 3 {
			continue
		}
		contestant := parts[0]
		base := strings.TrimSuffix(parts[len(parts)-1], path.Ext(parts[len(parts)-1]))
		label, ok := labels[strings.ToLower(base)]
		if !ok {
			continue
		}
		if len(parts) == 3 && !strings.EqualFold(parts[1], base) {
			continue
		}
		out = append(out, Source{Contestant: contestant, Label: label, Code: string(it.data)})
	}
	return out
}

func commonPrefix(items []item) string {
	if len(items) == 0 {
		return ""
	}
	var prefix string
	for i, it := range items {
		parts := strings.Split(it.name, "/")
		if i == 0 {
			if len(parts) < 3 {
				return ""
			}
			prefix = parts[0]
		} else if parts[0] != prefix {
			return ""
		}
	}
	return prefix
}

func cleanName(name string) (string, bool, error) {
	if len(name) == 0 || len(name) > maxPathBytes || !utf8.ValidString(name) {
		return "", false, invalid("invalid archive path")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", false, invalid("control character in archive path")
		}
	}
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(name, "/") || (len(name) >= 2 && ((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z')) && name[1] == ':') {
		return "", false, invalid("absolute archive path")
	}
	directory := strings.HasSuffix(name, "/")
	trimmed := strings.TrimSuffix(name, "/")
	for _, part := range strings.Split(trimmed, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false, invalid("unsafe archive path")
		}
	}
	return trimmed, directory, nil
}

func ignored(name string) bool {
	parts := strings.Split(name, "/")
	for _, part := range parts {
		if part == "__MACOSX" || part == ".DS_Store" {
			return true
		}
	}
	return false
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidArchive, fmt.Sprintf(format, args...))
}
