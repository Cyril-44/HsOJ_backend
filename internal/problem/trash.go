package problem

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// DeletedProblemSummary is one recycle-bin entry: a problem whose current
// revision is retracted.  The data lives on the existing retracted
// revision — no extra storage.
type DeletedProblemSummary struct {
	Slug      string    `json:"slug"`
	Title     string    `json:"title"`
	DomainID  uuid.UUID `json:"domainId"`
	DeletedAt time.Time `json:"deletedAt"`
	DeletedBy uuid.UUID `json:"deletedBy"`
	Reason    string    `json:"reason,omitempty"`
}

// AdminProblemTrash lists soft-deleted problems for the recycle bin,
// newest deletion first.  Platform administrators only; q filters by
// case-insensitive slug/title substring; acceptLanguage steers the title
// locale selection (RFC 7231 Accept-Language, "*" and q-values honored).
func (s *Service) AdminProblemTrash(actor uuid.UUID, acceptLanguage, q string) []DeletedProblemSummary {
	if s.identities == nil || !s.identities.IsAdmin(actor) {
		return nil
	}
	needle := strings.ToLower(strings.TrimSpace(q))
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries := make([]DeletedProblemSummary, 0)
	for _, p := range s.problems {
		if p.DeletedAt == nil {
			continue
		}
		current, ok := p.currentRevision()
		if !ok || current.State != StateRetracted {
			continue
		}
		title := bestLocaleTitle(current.Locales, acceptLanguage)
		if needle != "" && !trashMatches(p.Slug, current.Locales, needle) {
			continue
		}
		entries = append(entries, DeletedProblemSummary{
			Slug:      p.Slug,
			Title:     title,
			DomainID:  p.DomainID,
			DeletedAt: *p.DeletedAt,
			DeletedBy: current.CreatedBy,
			Reason:    current.Reason,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].DeletedAt.After(entries[j].DeletedAt)
	})
	return entries
}

// trashMatches reports whether the q needle hits the slug or ANY locale
// title (an admin typing the English name finds the zh-CN-titled problem
// regardless of their Accept-Language).
func trashMatches(slug string, locales []LocalizedContent, needle string) bool {
	if strings.Contains(strings.ToLower(slug), needle) {
		return true
	}
	for _, locale := range locales {
		if strings.Contains(strings.ToLower(locale.Title), needle) {
			return true
		}
	}
	return false
}

// bestLocaleTitle picks the title of the locale best matching the
// Accept-Language header, falling back to any titled locale (document
// order: zh-CN first as the site default).
func bestLocaleTitle(locales []LocalizedContent, acceptLanguage string) string {
	titled := make(map[string]string, len(locales))
	order := make([]string, 0, len(locales))
	for _, locale := range locales {
		if strings.TrimSpace(locale.Title) == "" {
			continue
		}
		key := strings.ToLower(locale.Locale)
		if _, seen := titled[key]; !seen {
			order = append(order, key)
		}
		titled[key] = locale.Title
	}
	if len(titled) == 0 {
		return ""
	}
	for _, tag := range parseAcceptLanguage(acceptLanguage) {
		if title, ok := titled[tag]; ok {
			return title
		}
		// Language-prefix match: "zh" accepts "zh-cn".
		for _, key := range order {
			if strings.HasPrefix(key, tag+"-") || tag == "*" {
				return titled[key]
			}
		}
	}
	return titled[order[0]]
}

// parseAcceptLanguage returns language tags ordered by preference
// (q-value descending; equal q keeps header order; "*" passes through).
func parseAcceptLanguage(header string) []string {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	type entry struct {
		tag string
		q   float64
		seq int
	}
	var entries []entry
	for seq, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		q := 1.0
		if i := strings.IndexByte(part, ';'); i >= 0 {
			tag := strings.TrimSpace(part[:i])
			for _, param := range strings.Split(part[i+1:], ";") {
				param = strings.TrimSpace(strings.ToLower(param))
				if strings.HasPrefix(param, "q=") {
					if parsed, err := strconv.ParseFloat(strings.TrimPrefix(param, "q="), 64); err == nil {
						q = parsed
					}
				}
			}
			part = tag
		}
		entries = append(entries, entry{tag: strings.ToLower(strings.TrimSpace(part)), q: q, seq: seq})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].q != entries[j].q {
			return entries[i].q > entries[j].q
		}
		return entries[i].seq < entries[j].seq
	})
	tags := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.q > 0 {
			tags = append(tags, e.tag)
		}
	}
	return tags
}
