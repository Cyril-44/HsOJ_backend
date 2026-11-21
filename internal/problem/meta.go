package problem

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// Problem metadata: curated tags and difficulty.
//
// Tags, difficulty and languages belong to the problem draft and are captured
// in its revision history. Tags follow "reference creates": an
// unknown name submitted on problem create or the meta update is inserted
// into the dictionary automatically; there is no dedicated create endpoint.

const (
	MaxTagsPerProblem = 16
	maxTagNameBytes   = 32
)

// Difficulty is an integer rating: the bigger, the harder.  0 means
// unrated (the default).  The convention for TopCoder archive problems is
// 1..5 mapping Div2 1, Div2 2, Div2 3 (= Div1 1), Div1 2, Div1 3 —
// easiest to hardest.
type Difficulty int

const DifficultyUnrated Difficulty = 0

// Tag is one dictionary entry; usageCount is the number of problems
// referencing it.
type Tag struct {
	ID         uuid.UUID `json:"id"`
	Name       string    `json:"name"`
	UsageCount int64     `json:"usageCount"`
}

// ProblemMetaUpdate is the PATCH /problems/{slug}/meta body: at least one
// field required, tags and languages are full replacements saved as a draft.
type ProblemMetaUpdate struct {
	Tags       *[]string          `json:"tags,omitempty"`
	Difficulty *Difficulty        `json:"difficulty,omitempty"`
	Languages  *[]ProblemLanguage `json:"languages,omitempty"`
}

var tagNameWhitespace = regexp.MustCompile(`\s+`)

// normalizeTagName trims and collapses internal whitespace, then enforces
// the 1..32-byte length.  Returned values are dictionary-canonical.
func normalizeTagName(raw string) (string, error) {
	name := strings.TrimSpace(tagNameWhitespace.ReplaceAllString(raw, " "))
	if name == "" {
		return "", fmt.Errorf("标签名不能为空")
	}
	if len(name) > maxTagNameBytes {
		return "", fmt.Errorf("标签名 %q 超过 32 字节", name)
	}
	return name, nil
}

// Ptr returns a pointer for input structs that distinguish "set" from
// "absent".
func (d Difficulty) Ptr() *Difficulty { return &d }

func validDifficulty(d Difficulty) bool {
	return d >= 0
}

// problemMeta is the current draft's metadata block. TagNames stores
// the canonical spellings; the dictionary (tagsByKey) is authoritative.
// Every write records the operating user and is captured in the revision chain.
type problemMeta struct {
	TagNames   []string   `json:"tagNames"`
	Difficulty Difficulty `json:"difficulty"`
	UpdatedBy  uuid.UUID  `json:"updatedBy,omitempty"`
	UpdatedAt  time.Time  `json:"updatedAt,omitempty"`
}

// ProblemMetaUpdateRequest validates and applies the meta update.  The
// returned ProblemDetail carries the refreshed tags/difficulty.
func (s *Service) ProblemMetaUpdateRequest(actor uuid.UUID, slug string, update ProblemMetaUpdate) (ProblemDetail, error) {
	if s.db != nil {
		var dbResult0 ProblemDetail
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "ProblemMetaUpdateRequest", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.ProblemMetaUpdateRequest(actor, slug, update)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if update.Tags == nil && update.Difficulty == nil && update.Languages == nil {
		return ProblemDetail{}, ErrInvalidInput
	}
	if update.Difficulty != nil && !validDifficulty(*update.Difficulty) {
		return ProblemDetail{}, ErrInvalidInput
	}
	if update.Languages != nil {
		// Pinned language list: known refs, shell-safe options, bounded
		// templates (same rules as problem create). Empty arrays disable
		// submissions and online IDE runs.
		if err := ValidateProblemLanguages(*update.Languages); err != nil {
			return ProblemDetail{}, ErrInvalidInput
		}
	}
	var names []string
	if update.Tags != nil {
		if len(*update.Tags) > MaxTagsPerProblem {
			return ProblemDetail{}, ErrInvalidInput
		}
		seen := map[string]struct{}{}
		names = make([]string, 0, len(*update.Tags))
		for _, raw := range *update.Tags {
			name, err := normalizeTagName(raw)
			if err != nil {
				return ProblemDetail{}, ErrInvalidInput
			}
			key := strings.ToLower(name)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			names = append(names, name)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(strings.ToLower(strings.TrimSpace(slug)))
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionEdit) {
		return ProblemDetail{}, ErrNotFound
	}
	if _, ok := p.currentRevision(); !ok {
		return ProblemDetail{}, ErrInvalidCurrentRevision
	}
	changed := update.Tags != nil && !slices.Equal(names, p.meta.TagNames) ||
		update.Difficulty != nil && *update.Difficulty != p.meta.Difficulty ||
		update.Languages != nil && !slices.Equal(*update.Languages, p.Languages)
	if !changed {
		return s.actorDetailLocked(actor, p), nil
	}
	if update.Tags != nil {
		for i, name := range names {
			names[i] = s.ensureTagLocked(name)
		}
		p.meta.TagNames = append([]string(nil), names...)
	}
	if update.Difficulty != nil {
		p.meta.Difficulty = *update.Difficulty
	}
	if update.Languages != nil {
		p.Languages = append([]ProblemLanguage(nil), *update.Languages...)
	}
	p.meta.UpdatedBy = actor
	p.meta.UpdatedAt = time.Now().UTC()
	return s.updateProblemLocked(actor, p, ProblemUpdate{Reason: "保存题目配置草稿"})
}

// ensureTagLocked resolves a tag reference to the dictionary entry,
// creating it on first reference ("reference creates").  The dictionary's
// canonical spelling wins over the caller's casing so one tag never
// forks into case variants.
func (s *Service) ensureTagLocked(name string) string {
	key := strings.ToLower(name)
	if s.tagLookup != nil {
		t, found, err := s.tagLookup(name)
		if err != nil {
			panic(err)
		}
		if found {
			s.tagsByKey[key] = t
			return t.Name
		}
	}
	if existing, ok := s.tagsByKey[key]; ok {
		return existing.Name
	}
	s.tagsByKey[key] = Tag{ID: uuid.New(), Name: name}

	return name
}

// canonicalTagName resolves the dictionary-canonical spelling.
func (s *Service) canonicalTagName(name string) (string, bool) {
	tag, ok := s.tagsByKey[strings.ToLower(name)]
	return tag.Name, ok
}

// ListTags serves GET /tags: q filters by case-insensitive substring
// (empty q returns the most used tags), ordered by usageCount descending.
func (s *Service) ListTags(q string, limit int) []Tag {
	tags := s.ListTagsPage(q, limit, 0)
	if limit > 0 && len(tags) > limit {
		return tags[:limit]
	}
	return tags
}

// ListTagsPage returns one stable popularity-ordered page and a lookahead row.
func (s *Service) ListTagsPage(q string, limit, offset int) []Tag {
	if s.db != nil {
		fetchLimit := 0
		if limit > 0 {
			fetchLimit = limit + 1
		}
		tags, err := s.databaseTags(q, fetchLimit, offset)
		if err != nil {
			panic(err)
		}
		return tags
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	usage := map[string]int64{}
	for _, p := range s.problems {
		if p.DeletedAt != nil {
			continue
		}
		for _, name := range p.meta.TagNames {
			key := strings.ToLower(name)
			usage[key]++
		}
	}
	query := strings.ToLower(strings.TrimSpace(q))
	out := make([]Tag, 0, len(s.tagsByKey))
	for key, tag := range s.tagsByKey {
		if query != "" && !strings.Contains(key, query) {
			continue
		}
		out = append(out, Tag{ID: tag.ID, Name: tag.Name, UsageCount: usage[key]})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UsageCount != out[j].UsageCount {
			return out[i].UsageCount > out[j].UsageCount
		}
		return out[i].Name < out[j].Name
	})
	if offset > 0 {
		if offset >= len(out) {
			return []Tag{}
		}
		out = out[offset:]
	}
	if limit > 0 && len(out) > limit+1 {
		out = out[:limit+1]
	}
	return out
}

// viewMetaLocked projects the metadata onto the wire shape: canonical tag
// spellings and the unrated default.
func (s *Service) viewMetaLocked(p *storedProblem) ([]string, Difficulty) {
	return append([]string{}, p.meta.TagNames...), p.meta.Difficulty
}
