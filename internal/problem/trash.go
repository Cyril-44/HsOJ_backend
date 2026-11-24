package problem

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/team"
)

// DeletedProblemSummary is one recycle-bin entry: a problem whose current
// revision is retracted.  The data lives on the existing retracted
// revision — no extra storage.
type DeletedProblemSummary struct {
	Slug      string    `json:"slug"`
	Title     string    `json:"title"`
	DeletedAt time.Time `json:"deletedAt"`
	DeletedBy uuid.UUID `json:"deletedBy"`
	Reason    string    `json:"reason,omitempty"`
}

// AdminProblemTrashPage lists one page of soft-deleted problems,
// newest deletion first.  Platform administrators only; q filters by
// case-insensitive slug/title substring; acceptLanguage steers the title
// locale selection (RFC 7231 Accept-Language, "*" and q-values honored).
func (s *Service) AdminProblemTrashPage(actor uuid.UUID, acceptLanguage, q string, page, size int) ([]DeletedProblemSummary, int, error) {
	needle := strings.ToLower(strings.TrimSpace(q))
	if s.db != nil {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, 0, err
		}
		defer tx.Rollback()
		allowed, err := team.HasAdminPermission(context.Background(), tx, actor, "admin.trash.manage")
		if err != nil {
			return nil, 0, err
		}
		if !allowed {
			return nil, 0, ErrNotFound
		}
		prefix := `WITH matches AS (SELECT p.slug,p.deleted_at,r.created_by,r.reason,c.summary->'branches' branches FROM problem.problems p JOIN problem.revisions r ON r.id=p.current_revision_id JOIN problem.content_versions c ON c.id=r.content_id WHERE p.deleted_at IS NOT NULL AND ($1='' OR strpos(lower(p.slug),$1)>0 OR EXISTS(SELECT 1 FROM jsonb_array_elements(c.summary->'branches') b WHERE strpos(lower(b->>'title'),$1)>0)))`
		var total int
		if err := tx.QueryRow(prefix+` SELECT count(*) FROM matches`, needle).Scan(&total); err != nil {
			return nil, 0, err
		}
		rows, err := tx.Query(prefix+` SELECT slug,deleted_at,COALESCE(created_by,'`+zeroID+`'),reason,branches FROM matches ORDER BY deleted_at DESC,slug COLLATE "C" LIMIT $2 OFFSET $3`, needle, size, (page-1)*size)
		if err != nil {
			return nil, 0, err
		}
		out := []DeletedProblemSummary{}
		for rows.Next() {
			var entry DeletedProblemSummary
			var raw []byte
			var branches []LocalizedContent
			if err := rows.Scan(&entry.Slug, &entry.DeletedAt, &entry.DeletedBy, &entry.Reason, &raw); err != nil {
				rows.Close()
				return nil, 0, err
			}
			if err := json.Unmarshal(raw, &branches); err != nil {
				rows.Close()
				return nil, 0, err
			}
			entry.Title = bestBranchTitle(branches, acceptLanguage)
			out = append(out, entry)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, 0, err
		}
		return out, total, tx.Commit()
	}
	if !s.hasMemoryAdminPermission(actor, "admin.trash.manage") {
		return nil, 0, ErrNotFound
	}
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
		title := bestBranchTitle(current.Branches, acceptLanguage)
		if needle != "" && !trashMatches(p.Slug, current.Branches, needle) {
			continue
		}
		entries = append(entries, DeletedProblemSummary{
			Slug:      p.Slug,
			Title:     title,
			DeletedAt: *p.DeletedAt,
			DeletedBy: current.CreatedBy,
			Reason:    current.Reason,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].DeletedAt.After(entries[j].DeletedAt)
	})
	start := min((page-1)*size, len(entries))
	return entries[start:min(start+size, len(entries))], len(entries), nil
}

// RestoreProblemFromTrash restores a deleted problem only for a caller with
// the site trash capability. Authorization and the restore share one SQL tx.
func (s *Service) RestoreProblemFromTrash(ctx context.Context, actor uuid.UUID, slug, reason string) (ProblemDetail, error) {
	return s.restoreProblem(ctx, actor, slug, reason, true)
}

func (s *Service) hasMemoryAdminPermission(actor uuid.UUID, permission string) bool {
	if s.identities != nil && s.identities.IsAdmin(actor) {
		return true
	}
	resolver, ok := s.identities.(interface {
		AdminPermissions(context.Context, uuid.UUID) ([]string, error)
	})
	if !ok {
		return false
	}
	permissions, err := resolver.AdminPermissions(context.Background(), actor)
	if err != nil {
		return false
	}
	for _, code := range permissions {
		if code == permission {
			return true
		}
	}
	return false
}

func (s *Service) canManageTrash(ctx context.Context, actor uuid.UUID) (bool, error) {
	if s.transaction != nil {
		return team.HasAdminPermission(ctx, s.transaction, actor, "admin.trash.manage")
	}
	return s.hasMemoryAdminPermission(actor, "admin.trash.manage"), nil
}

// trashMatches reports whether the q needle hits the slug or ANY locale
// title (an admin typing the English name finds the zh-CN-titled problem
// regardless of their Accept-Language).
func trashMatches(slug string, branches []LocalizedContent, needle string) bool {
	if strings.Contains(strings.ToLower(slug), needle) {
		return true
	}
	for _, branch := range branches {
		if strings.Contains(strings.ToLower(branch.Title), needle) {
			return true
		}
	}
	return false
}

// bestBranchTitle picks the title of the branch whose language hint best
// matches the Accept-Language header, falling back to the first titled
// branch (document order; branches without a hint never match a tag but
// still serve as the fallback).
func bestBranchTitle(branches []LocalizedContent, acceptLanguage string) string {
	titled := make(map[string]string, len(branches))
	order := make([]string, 0, len(branches))
	first := ""
	for _, branch := range branches {
		if strings.TrimSpace(branch.Title) == "" {
			continue
		}
		if first == "" {
			first = branch.Title
		}
		key := strings.ToLower(branch.Language)
		if _, seen := titled[key]; !seen {
			order = append(order, key)
		}
		titled[key] = branch.Title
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
	return first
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
