package content

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// Directory reads select only current rows. SQL applies safe scalar/search
// filters before decoding; Go then applies the existing per-resource ACL
// checks before count and pagination.
func (s *Service) listPostsSQL(actor uuid.UUID, query PostQuery) (Page, error) {
	if query.Visibility != nil && !validVisibility(*query.Visibility) {
		return Page{}, ErrInvalidInput
	}
	normalized, offset, err := normalizeListQuery(query.ListQuery)
	if err != nil {
		return Page{}, err
	}
	query.ListQuery = normalized
	if query.Sort != "createdAt" && query.Sort != "updatedAt" && query.Sort != "title" {
		return Page{}, ErrInvalidInput
	}
	args := []any{}
	where := []string{"deleted_at IS NULL"}
	add := func(value any) string { args = append(args, value); return fmt.Sprintf("$%d", len(args)) }
	if query.CreatedFrom != nil {
		where = append(where, "(data->>'createdAt')::timestamptz >= "+add(query.CreatedFrom.UTC()))
	}
	if query.CreatedBefore != nil {
		where = append(where, "(data->>'createdAt')::timestamptz < "+add(query.CreatedBefore.UTC()))
	}
	if query.TeamID != nil {
		if *query.TeamID == uuid.Nil {
			where = append(where, "data->>'teamId' IS NULL")
		} else {
			where = append(where, "data->>'teamId'="+add(query.TeamID.String()))
		}
	}
	if query.AuthorID != uuid.Nil {
		where = append(where, "data->>'authorId'="+add(query.AuthorID.String()))
	}
	if query.Visibility != nil {
		where = append(where, "data->>'visibility'="+add(string(*query.Visibility)))
	}
	if q := strings.ToLower(query.Q); q != "" {
		p := add(q)
		where = append(where, "(strpos(lower(COALESCE(data->>'title','')),"+p+")>0 OR strpos(lower(COALESCE(data->>'body','')),"+p+")>0)")
	}
	order := map[string]string{"createdAt": "data->>'createdAt'", "updatedAt": "data->>'updatedAt'", "title": "lower(data->>'title')"}[query.Sort]
	direction := "ASC"
	if query.Order == "desc" {
		direction = "DESC"
	}
	rows, err := s.db.Query(`SELECT data - 'body' FROM content.posts WHERE `+strings.Join(where, " AND ")+` ORDER BY `+order+` `+direction+`, id `+direction, args...)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	current := make([]Post, 0)
	for rows.Next() {
		var raw []byte
		var post Post
		if err := rows.Scan(&raw); err != nil {
			return Page{}, err
		}
		if err := json.Unmarshal(raw, &post); err != nil {
			return Page{}, err
		}
		current = append(current, post)
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	if err := rows.Close(); err != nil {
		return Page{}, err
	}
	items := make([]storedPost, 0, len(current))
	aclQuery := query
	aclQuery.Q = "" // SQL already evaluated the equivalent title/body search.
	for _, post := range current {
		stored := storedPost{Post: post}
		if s.postListableLocked(actor, &stored, aclQuery) {
			items = append(items, stored)
		}
	}
	// SQL and in-memory comparators use the same ordering and deterministic ID tie-break.
	sort.Slice(items, func(i, j int) bool {
		if items[i].IsPinned != items[j].IsPinned {
			return items[i].IsPinned
		}
		cmp := comparePosts(items[i], items[j], query.Sort)
		if query.Order == "desc" {
			return cmp > 0
		}
		return cmp < 0
	})
	offset = min(offset, len(items))
	end := offset + min(query.Limit, len(items)-offset)
	pagedIDs := make([]uuid.UUID, 0, max(0, end-offset))
	for i := offset; i < end; i++ {
		pagedIDs = append(pagedIDs, items[i].ID)
	}
	votes, err := queryPostVotesTx(context.Background(), s.db, pagedIDs, actor)
	if err != nil {
		return Page{}, err
	}
	return postPage(s.names, items, query, offset, votes), nil
}

func postPage(names Names, items []storedPost, query PostQuery, offset int, votes map[uuid.UUID]PostVoteSummary) Page {
	out := make([]PostListItem, 0, query.Limit)
	offset = min(offset, len(items))
	end := offset + min(query.Limit, len(items)-offset)
	for i := offset; i < end; i++ {
		item := PostListItem{Post: items[i].Post.withHydratedMeta(names, votes[items[i].ID])}
		item.Body = ""
		out = append(out, item)
	}
	next := ""
	if end < len(items) {
		next = encodeCursor(end)
	}
	return Page{Items: out, NextCursor: next, Total: len(items), Page: query.Page, PageSize: query.PageSize}
}

func (s *Service) listDiscussionsSQL(actor uuid.UUID, query DiscussionQuery) (Page, error) {
	normalized, offset, err := normalizeListQuery(query.ListQuery)
	if err != nil {
		return Page{}, err
	}
	query.ListQuery = normalized
	if query.Sort != "createdAt" && query.Sort != "updatedAt" && query.Sort != "floorCount" {
		return Page{}, ErrInvalidInput
	}
	args := []any{}
	where := []string{"deleted_at IS NULL"}
	add := func(value any) string { args = append(args, value); return fmt.Sprintf("$%d", len(args)) }
	if query.CreatedFrom != nil {
		where = append(where, "(data->>'createdAt')::timestamptz >= "+add(query.CreatedFrom.UTC()))
	}
	if query.CreatedBefore != nil {
		where = append(where, "(data->>'createdAt')::timestamptz < "+add(query.CreatedBefore.UTC()))
	}
	if query.TeamID != nil {
		if *query.TeamID == uuid.Nil {
			where = append(where, "data->>'teamId' IS NULL")
		} else {
			where = append(where, "data->>'teamId'="+add(query.TeamID.String()))
		}
	}
	if query.AuthorID != uuid.Nil {
		where = append(where, "data->>'authorId'="+add(query.AuthorID.String()))
	}
	if query.Pinned != nil {
		where = append(where, "(data->>'isPinned')::boolean="+add(*query.Pinned))
	}
	if q := strings.ToLower(query.Q); q != "" {
		p := add(q)
		where = append(where, "(strpos(lower(COALESCE(data->>'title','')),"+p+")>0 OR strpos(lower(COALESCE(data->>'body','')),"+p+")>0)")
	}
	order := map[string]string{"createdAt": "data->>'createdAt'", "updatedAt": "data->>'updatedAt'", "floorCount": "COALESCE((data->>'floorCount')::int,0)"}[query.Sort]
	direction := "ASC"
	if query.Order == "desc" {
		direction = "DESC"
	}
	rows, err := s.db.Query(`SELECT data - 'body' FROM content.discussions WHERE `+strings.Join(where, " AND ")+` ORDER BY (data->>'isPinned')::boolean DESC, `+order+` `+direction+`, id `+direction, args...)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	current := make([]Discussion, 0)
	for rows.Next() {
		var raw []byte
		var discussion Discussion
		if err := rows.Scan(&raw); err != nil {
			return Page{}, err
		}
		if err := json.Unmarshal(raw, &discussion); err != nil {
			return Page{}, err
		}
		current = append(current, discussion)
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	if err := rows.Close(); err != nil {
		return Page{}, err
	}
	items := make([]storedDiscussion, 0, len(current))
	for _, discussion := range current {
		stored := storedDiscussion{Discussion: discussion}
		if stored.DeletedAt != nil || actor != stored.AuthorID && stored.ModerationState != ModerationPublished || !s.canReadDiscussionLocked(actor, &stored) {
			continue
		}
		items = append(items, stored)
	}
	// Pinned-first ordering is applied consistently after ACL filtering.
	sort.Slice(items, func(i, j int) bool {
		if items[i].IsPinned != items[j].IsPinned {
			return items[i].IsPinned
		}
		cmp := compareDiscussions(items[i], items[j], query.Sort)
		if query.Order == "desc" {
			return cmp > 0
		}
		return cmp < 0
	})
	out := make([]DiscussionListItem, 0, query.Limit)
	offset = min(offset, len(items))
	end := offset + min(query.Limit, len(items)-offset)
	for i := offset; i < end; i++ {
		item := DiscussionListItem{Discussion: items[i].Discussion.withHydratedMeta(s.names)}
		item.Body = ""
		out = append(out, item)
	}
	next := ""
	if end < len(items) {
		next = encodeCursor(end)
	}
	return Page{Items: out, NextCursor: next, Total: len(items), Page: query.Page, PageSize: query.PageSize}, nil
}
