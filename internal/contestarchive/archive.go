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
	"hsoj/internal/platform/config"
)

const (
	MaxZIPBytes    = config.DefaultBatchUploadBytes
	MaxSources     = config.DefaultBatchMaxSources
	MaxSourceBytes = config.DefaultBatchSingleSourceBytes
	// Each source may have a contestant directory and a per-problem directory,
	// plus one shared wrapper directory.
	maxEntries        = 3*MaxSources + 1
	maxPathBytes      = 4096
	maxWrapperDepth   = 8
	maxExpectedLabels = 16
)

// Limits bounds archive parsing and merging. Zero or negative fields use
// the package defaults; MaxEntries defaults to 3*MaxSources + 1.
type Limits struct {
	MaxZIPBytes    int64
	MaxSourceBytes int64
	MaxSources     int
	MaxEntries     int
}

// DefaultLimits returns the default package bounds for contest source archives.
func DefaultLimits() Limits {
	return Limits{
		MaxZIPBytes:    MaxZIPBytes,
		MaxSourceBytes: MaxSourceBytes,
		MaxSources:     MaxSources,
		MaxEntries:     maxEntries,
	}
}

func (l Limits) normalized() Limits {
	if l.MaxZIPBytes <= 0 {
		l.MaxZIPBytes = MaxZIPBytes
	}
	if l.MaxSourceBytes <= 0 {
		l.MaxSourceBytes = MaxSourceBytes
	}
	if l.MaxSources <= 0 {
		l.MaxSources = MaxSources
	}
	if l.MaxEntries <= 0 {
		l.MaxEntries = 3*l.MaxSources + 1
	}
	return l
}

const (
	ReasonTooLarge            = "archive_too_large"
	ReasonBatchSourceLimit    = "contest_batch_source_limit"
	ReasonUnreadable          = "archive_unreadable"
	ReasonTooManyEntries      = "archive_too_many_entries"
	ReasonUnsupportedEntry    = "archive_unsupported_entry"
	ReasonUnsafePath          = "archive_unsafe_path"
	ReasonNoSources           = "archive_no_sources"
	ReasonInvalidLayout       = "archive_invalid_layout"
	ReasonInvalidContestant   = "archive_invalid_contestant"
	ReasonAmbiguousContestant = "archive_ambiguous_contestant"
	ReasonDuplicateSource     = "archive_duplicate_source"
	SkipUnsupportedFile       = "unsupported_file"
	SkipSourceTooLarge        = "source_too_large"
	SkipUnmatchedProblem      = "unmatched_problem"
	SkipInvalidLayout         = "invalid_layout"
	SkipInvalidContestant     = "invalid_contestant"
	SkipDuplicateSource       = "duplicate_source"
	SkipAmbiguousContestant   = "ambiguous_contestant"
)

var ErrInvalidArchive = errors.New("invalid contest source archive")

// ErrBatchSourceLimit reports that accepted sources exceed the caller's
// cumulative contest-batch decoding budget.
var ErrBatchSourceLimit = errors.New(ReasonBatchSourceLimit)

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
	if e.Reason == ReasonBatchSourceLimit {
		return errors.Join(ErrInvalidArchive, ErrBatchSourceLimit)
	}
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

type SkippedFile struct {
	Path   string
	Reason string
}
type Result struct {
	Sources []Source
	Skipped []SkippedFile
}

// LooseEntry represents an uploaded loose source or extra file with a relative path.
type LooseEntry struct {
	Path string
	Data []byte
}

type item struct {
	name string
	data []byte
}

func buildSpecMaps(specs []ProblemSpec) (map[string]string, map[string]int, []string, error) {
	labelByFold := make(map[string]string, len(specs))
	labelOrder := make(map[string]int, len(specs))
	for idx, spec := range specs {
		if spec.Label == "" || !utf8.ValidString(spec.Label) {
			return nil, nil, nil, parseInvalid(ReasonInvalidLayout, "", nil, "invalid contest label")
		}
		key := strings.ToLower(spec.Label)
		if _, exists := labelByFold[key]; exists {
			return nil, nil, nil, parseInvalid(ReasonInvalidLayout, "", nil, "contest labels are ambiguous")
		}
		labelByFold[key] = spec.Label
		labelOrder[spec.Label] = idx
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
	return aliasToLabel, labelOrder, expectedLabels, nil
}

func sortSources(sources []Source, labelOrder map[string]int) {
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].Contestant != sources[j].Contestant {
			return sources[i].Contestant < sources[j].Contestant
		}
		oi, okI := labelOrder[sources[i].Label]
		oj, okJ := labelOrder[sources[j].Label]
		if okI && okJ && oi != oj {
			return oi < oj
		}
		if okI != okJ {
			return okI
		}
		return sources[i].Label < sources[j].Label
	})
}

// Parse reads source files from a ZIP archive using contest problem labels only.
func Parse(r io.ReaderAt, size int64, labels []string) (Result, error) {
	specs := make([]ProblemSpec, 0, len(labels))
	for _, label := range labels {
		specs = append(specs, ProblemSpec{Label: label})
	}
	return ParseProblems(r, size, specs)
}

// ParseProblems reads source files from a ZIP archive using primary problem labels
// and optional unambiguous aliases without extracting entries to disk.
func ParseProblems(r io.ReaderAt, size int64, specs []ProblemSpec) (Result, error) {
	limits := DefaultLimits()
	return parseProblemsWithBudget(r, size, specs, limits.MaxZIPBytes, false, limits)
}

// ParseProblemsWithBudget parses one archive while ensuring the selected
// sources fit in the caller's remaining cumulative source budget. It is useful
// when a batch contains multiple archives, so the budget is enforced before
// source contents are materialized.
func ParseProblemsWithBudget(r io.ReaderAt, size int64, specs []ProblemSpec, budget int64) (Result, error) {
	return ParseProblemsWithLimits(r, size, specs, budget, DefaultLimits())
}

// ParseProblemsWithLimits parses one archive using explicit archive/source limits.
func ParseProblemsWithLimits(r io.ReaderAt, size int64, specs []ProblemSpec, budget int64, limits Limits) (Result, error) {
	return parseProblemsWithBudget(r, size, specs, budget, true, limits)
}

func parseProblemsWithBudget(r io.ReaderAt, size int64, specs []ProblemSpec, budget int64, batchBudget bool, limits Limits) (Result, error) {
	limits = limits.normalized()
	if budget < 0 {
		budget = 0
	}
	if size < 0 || size > limits.MaxZIPBytes {
		return Result{}, parseInvalid(ReasonTooLarge, "", nil, "archive exceeds %d byte limit", limits.MaxZIPBytes)
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return Result{}, parseInvalid(ReasonUnreadable, "", nil, "cannot read ZIP directory: %v", err)
	}
	if len(zr.File) > limits.MaxEntries {
		return Result{}, parseInvalid(ReasonTooManyEntries, "", nil, "archive has too many entries")
	}

	aliasToLabel, labelOrder, expectedLabels, err := buildSpecMaps(specs)
	if err != nil {
		return Result{}, err
	}

	items := make([]item, 0, len(zr.File))
	files := make([]*zip.File, 0, len(zr.File))
	result := Result{}
	entryOrder := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		name, directory, err := cleanName(f.Name)
		if err != nil {
			return Result{}, err
		}
		mode := f.Mode()
		if directory || mode.IsDir() {
			continue
		}
		entryOrder = append(entryOrder, name)
		if !mode.IsRegular() {
			result.Skipped = append(result.Skipped, SkippedFile{name, SkipUnsupportedFile})
			continue
		}
		isSource := strings.EqualFold(path.Ext(name), ".cpp")
		if ignored(name) || !isSource {
			result.Skipped = append(result.Skipped, SkippedFile{name, SkipUnsupportedFile})
			continue
		}
		if f.UncompressedSize64 > uint64(limits.MaxSourceBytes) {
			result.Skipped = append(result.Skipped, SkippedFile{name, SkipSourceTooLarge})
			continue
		}
		if len(items) >= limits.MaxSources {
			return Result{}, parseInvalid(ReasonTooManyEntries, name, nil, "archive has more than %d sources", limits.MaxSources)
		}
		items = append(items, item{name: name})
		files = append(files, f)
	}

	if len(items) == 0 {
		if len(result.Skipped) == 0 {
			return Result{}, parseInvalid(ReasonNoSources, "", expectedLabels, "archive contains no eligible C++ sources")
		}
		orderSkipped(result.Skipped, entryOrder)
		return result, nil
	}
	parsed, skipped := resolveItems(items, aliasToLabel)
	result.Skipped = append(result.Skipped, skipped...)
	var selectedBytes int64
	for _, entry := range parsed {
		selectedBytes += int64(files[entry.index].UncompressedSize64)
	}
	if selectedBytes > budget {
		if batchBudget {
			return Result{}, parseBatchSourceLimit(selectedBytes, budget)
		}
		return Result{}, parseInvalid(ReasonTooLarge, "", nil, "selected source data exceeds %d byte limit", limits.MaxZIPBytes)
	}
	result.Sources = make([]Source, 0, len(parsed))
	for _, entry := range parsed {
		f := files[entry.index]
		reader, err := f.Open()
		if err != nil {
			return Result{}, parseInvalid(ReasonUnreadable, items[entry.index].name, nil, "cannot open selected source: %v", err)
		}
		data, readErr := io.ReadAll(io.LimitReader(reader, limits.MaxSourceBytes+1))
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil || uint64(len(data)) != f.UncompressedSize64 {
			return Result{}, parseInvalid(ReasonUnreadable, items[entry.index].name, nil, "cannot read selected source")
		}
		entry.source.Code = string(data)
		result.Sources = append(result.Sources, entry.source)
	}
	sortSources(result.Sources, labelOrder)
	orderSkipped(result.Skipped, entryOrder)
	return result, nil
}

// ParseEntries parses a group of loose uploaded files using the same wrapper-peeling,
// alias resolution, and skip diagnostics as ParseProblems.
func ParseEntries(entries []LooseEntry, specs []ProblemSpec) (Result, error) {
	limits := DefaultLimits()
	return parseEntriesWithBudget(entries, specs, limits.MaxZIPBytes, false, limits)
}

// ParseEntriesWithBudget parses loose files while ensuring selected source
// contents fit in the caller's remaining cumulative source budget.
func ParseEntriesWithBudget(entries []LooseEntry, specs []ProblemSpec, budget int64) (Result, error) {
	return ParseEntriesWithLimits(entries, specs, budget, DefaultLimits())
}

// ParseEntriesWithLimits parses loose files using explicit entry and source limits.
func ParseEntriesWithLimits(entries []LooseEntry, specs []ProblemSpec, budget int64, limits Limits) (Result, error) {
	return parseEntriesWithBudget(entries, specs, budget, true, limits)
}

func parseEntriesWithBudget(entries []LooseEntry, specs []ProblemSpec, budget int64, batchBudget bool, limits Limits) (Result, error) {
	limits = limits.normalized()
	if budget < 0 {
		budget = 0
	}
	if len(entries) > limits.MaxEntries {
		return Result{}, parseInvalid(ReasonTooManyEntries, "", nil, "upload has too many entries")
	}
	aliasToLabel, labelOrder, expectedLabels, err := buildSpecMaps(specs)
	if err != nil {
		return Result{}, err
	}
	items := make([]item, 0, len(entries))
	result := Result{}
	entryOrder := make([]string, 0, len(entries))
	for _, raw := range entries {
		name, directory, cleanErr := cleanName(raw.Path)
		if cleanErr != nil {
			return Result{}, cleanErr
		}
		if directory {
			continue
		}
		entryOrder = append(entryOrder, name)
		isSource := strings.EqualFold(path.Ext(name), ".cpp")
		if ignored(name) || !isSource {
			result.Skipped = append(result.Skipped, SkippedFile{name, SkipUnsupportedFile})
			continue
		}
		if int64(len(raw.Data)) > limits.MaxSourceBytes {
			result.Skipped = append(result.Skipped, SkippedFile{name, SkipSourceTooLarge})
			continue
		}
		if len(items) >= limits.MaxSources {
			return Result{}, parseInvalid(ReasonTooManyEntries, name, nil, "upload has more than %d sources", limits.MaxSources)
		}
		items = append(items, item{name: name, data: raw.Data})
	}
	if len(items) == 0 {
		if len(result.Skipped) == 0 {
			return Result{}, parseInvalid(ReasonNoSources, "", expectedLabels, "upload contains no eligible C++ sources")
		}
		orderSkipped(result.Skipped, entryOrder)
		return result, nil
	}
	parsed, skipped := resolveItems(items, aliasToLabel)
	result.Skipped = append(result.Skipped, skipped...)
	var selectedBytes int64
	for _, entry := range parsed {
		selectedBytes += int64(len(items[entry.index].data))
	}
	if selectedBytes > budget {
		if batchBudget {
			return Result{}, parseBatchSourceLimit(selectedBytes, budget)
		}
		return Result{}, parseInvalid(ReasonTooLarge, "", nil, "selected source data exceeds %d byte limit", limits.MaxZIPBytes)
	}
	result.Sources = make([]Source, 0, len(parsed))
	for _, entry := range parsed {
		entry.source.Code = string(items[entry.index].data)
		result.Sources = append(result.Sources, entry.source)
	}
	sortSources(result.Sources, labelOrder)
	orderSkipped(result.Skipped, entryOrder)
	return result, nil
}

func parseBatchSourceLimit(size, budget int64) error {
	return parseInvalid(ReasonBatchSourceLimit, "", nil, "selected source data exceeds remaining %d byte budget (requires %d bytes)", budget, size)
}

// MergeResults stitches multiple parsed archive/loose-file uploads into a single
// batch result, letting later uploads override earlier (contestant, label) pairs
// while preserving configured problem ordering and byte/source limits.
func MergeResults(parts []Result, specs []ProblemSpec) (Result, error) {
	limits := DefaultLimits()
	return mergeResultsWithBudget(parts, specs, limits.MaxZIPBytes, false, limits)
}

// MergeResultsWithBudget stitches parsed parts together while enforcing the
// cumulative accepted-source budget across every part, including sources later
// overridden by another part.
func MergeResultsWithBudget(parts []Result, specs []ProblemSpec, budget int64) (Result, error) {
	return MergeResultsWithLimits(parts, specs, budget, DefaultLimits())
}

// MergeResultsWithLimits stitches parsed parts together using explicit limits.
func MergeResultsWithLimits(parts []Result, specs []ProblemSpec, budget int64, limits Limits) (Result, error) {
	return mergeResultsWithBudget(parts, specs, budget, true, limits)
}

func mergeResultsWithBudget(parts []Result, specs []ProblemSpec, budget int64, batchBudget bool, limits Limits) (Result, error) {
	limits = limits.normalized()
	if budget < 0 {
		budget = 0
	}
	_, labelOrder, expectedLabels, err := buildSpecMaps(specs)
	if err != nil {
		return Result{}, err
	}
	var decodedBytes int64
	for _, part := range parts {
		for _, src := range part.Sources {
			decodedBytes += int64(len(src.Code))
			if decodedBytes > budget {
				if batchBudget {
					return Result{}, parseBatchSourceLimit(decodedBytes, budget)
				}
				return Result{}, parseInvalid(ReasonTooLarge, "", nil, "selected source data exceeds %d byte limit", limits.MaxZIPBytes)
			}
		}
	}
	if len(parts) == 1 {
		out := parts[0]
		sortSources(out.Sources, labelOrder)
		return out, nil
	}
	canonicalContestant := make(map[string]string)
	byKey := make(map[string]Source)
	var skipped []SkippedFile
	for _, part := range parts {
		skipped = append(skipped, part.Skipped...)
		for _, src := range part.Sources {
			foldContestant := strings.ToLower(src.Contestant)
			name, ok := canonicalContestant[foldContestant]
			if !ok {
				name = src.Contestant
				canonicalContestant[foldContestant] = name
			}
			src.Contestant = name
			key := foldContestant + "\x00" + strings.ToLower(src.Label)
			byKey[key] = src
		}
	}
	if len(byKey) == 0 && len(skipped) == 0 {
		return Result{}, parseInvalid(ReasonNoSources, "", expectedLabels, "upload contains no eligible C++ sources")
	}
	if len(byKey) > limits.MaxSources {
		return Result{}, parseInvalid(ReasonTooManyEntries, "", nil, "upload has more than %d sources", limits.MaxSources)
	}
	sources := make([]Source, 0, len(byKey))
	var totalBytes int64
	for _, src := range byKey {
		totalBytes += int64(len(src.Code))
		if totalBytes > budget {
			if batchBudget {
				return Result{}, parseBatchSourceLimit(totalBytes, budget)
			}
			return Result{}, parseInvalid(ReasonTooLarge, "", nil, "selected source data exceeds %d byte limit", limits.MaxZIPBytes)
		}
		sources = append(sources, src)
	}
	sortSources(sources, labelOrder)
	return Result{Sources: sources, Skipped: skipped}, nil
}

func orderSkipped(skipped []SkippedFile, entries []string) {
	positions := make(map[string]int, len(entries))
	for i, name := range entries {
		if _, ok := positions[name]; !ok {
			positions[name] = i
		}
	}
	sort.SliceStable(skipped, func(i, j int) bool { return positions[skipped[i].Path] < positions[skipped[j].Path] })
}

// resolveItems checks the unwrapped archive and every bounded path-derived
// wrapper in O(entries * maxWrapperDepth), so stray files cannot force quadratic scans.
type resolvedSource struct {
	index  int
	source Source
}
type wrapperChoice struct {
	prefix string
	depth  int
	mapped map[int]Source
}

func resolveItems(items []item, aliases map[string]string) ([]resolvedSource, []SkippedFile) {
	choices := map[string]*wrapperChoice{"": {prefix: "", mapped: map[int]Source{}}}
	for i, it := range items {
		parts := strings.Split(it.name, "/")
		depths := []int{len(parts) - 2, len(parts) - 3}
		for _, depth := range depths {
			if depth < 0 || depth > maxWrapperDepth || depth >= len(parts) {
				continue
			}
			prefix := strings.Join(parts[:depth], "/")
			if source, ok := mapOne(strings.Join(parts[depth:], "/"), aliases); ok {
				c := choices[prefix]
				if c == nil {
					c = &wrapperChoice{prefix: prefix, depth: depth, mapped: map[int]Source{}}
					choices[prefix] = c
				}
				c.mapped[i] = source
			}
		}
	}
	var best *wrapperChoice
	bestScore := -1
	for _, c := range choices {
		score := candidateScore(c)
		if best == nil || score > bestScore || (score == bestScore && c.depth < best.depth) || (score == bestScore && c.depth == best.depth && c.prefix < best.prefix) {
			best = c
			bestScore = score
		}
	}
	selected := map[int]Source{}
	if best != nil {
		selected = best.mapped
	}
	var skipped []SkippedFile
	for i, it := range items {
		if _, ok := selected[i]; !ok {
			reason := SkipUnmatchedProblem
			if !validSourceShape(it.name, best.prefix) || emptySourceStem(it.name, best.prefix) {
				reason = SkipInvalidLayout
			}
			skipped = append(skipped, SkippedFile{it.name, reason})
		}
	}
	groups := map[string][]int{}
	contestants := map[string]map[string]bool{}
	for i, s := range selected {
		folded := strings.ToLower(s.Contestant)
		key := folded + "\x00" + strings.ToLower(s.Label)
		groups[key] = append(groups[key], i)
		if contestants[folded] == nil {
			contestants[folded] = map[string]bool{}
		}
		contestants[folded][s.Contestant] = true
	}
	blocked := map[int]string{}
	for _, indices := range groups {
		if len(indices) > 1 {
			for _, i := range indices {
				blocked[i] = SkipDuplicateSource
			}
		}
	}
	for i, s := range selected {
		if len(contestants[strings.ToLower(s.Contestant)]) > 1 {
			blocked[i] = SkipAmbiguousContestant
		} else if !validContestant(s.Contestant) {
			blocked[i] = SkipInvalidContestant
		}
	}
	var out []resolvedSource
	for i, s := range selected {
		if reason := blocked[i]; reason != "" {
			skipped = append(skipped, SkippedFile{items[i].name, reason})
			continue
		}
		out = append(out, resolvedSource{i, s})
	}
	// Keep diagnostics in original ZIP order, independent of the source sort.
	order := map[string]int{}
	for i, it := range items {
		order[it.name] = i
	}
	sort.SliceStable(skipped, func(i, j int) bool { return order[skipped[i].Path] < order[skipped[j].Path] })
	return out, skipped
}

func candidateScore(c *wrapperChoice) int {
	keys := map[string]int{}
	names := map[string]map[string]bool{}
	for _, s := range c.mapped {
		if !validContestant(s.Contestant) {
			continue
		}
		k := strings.ToLower(s.Contestant) + "\x00" + strings.ToLower(s.Label)
		keys[k]++
		f := strings.ToLower(s.Contestant)
		if names[f] == nil {
			names[f] = map[string]bool{}
		}
		names[f][s.Contestant] = true
	}
	score := 0
	for _, s := range c.mapped {
		if !validContestant(s.Contestant) {
			continue
		}
		k := strings.ToLower(s.Contestant) + "\x00" + strings.ToLower(s.Label)
		if keys[k] == 1 && len(names[strings.ToLower(s.Contestant)]) == 1 {
			score++
		}
	}
	return score
}

func emptySourceStem(name, prefix string) bool {
	if prefix != "" && strings.HasPrefix(name, prefix+"/") {
		name = strings.TrimPrefix(name, prefix+"/")
	}
	parts := strings.Split(name, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return false
	}
	return strings.TrimSuffix(parts[len(parts)-1], path.Ext(parts[len(parts)-1])) == ""
}

func validContestant(value string) bool {
	return utf8.RuneCountInString(value) <= 120 && strings.TrimFunc(value, unicode.IsSpace) != ""
}

func mapOne(name string, aliases map[string]string) (Source, bool) {
	parts := strings.Split(name, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return Source{}, false
	}
	contestant := parts[0]
	base := strings.TrimSuffix(parts[len(parts)-1], path.Ext(parts[len(parts)-1]))
	label, ok := aliases[strings.ToLower(base)]
	if !ok {
		return Source{}, false
	}
	if len(parts) == 3 && !strings.EqualFold(parts[1], base) && aliases[strings.ToLower(parts[1])] != label {
		return Source{}, false
	}
	return Source{Contestant: contestant, Label: label}, true
}

func validSourceShape(name, prefix string) bool {
	if prefix != "" {
		if !strings.HasPrefix(name, prefix+"/") {
			return false
		}
		name = strings.TrimPrefix(name, prefix+"/")
	}
	parts := strings.Split(name, "/")
	return len(parts) == 2 || len(parts) == 3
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
