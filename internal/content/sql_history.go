package content

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// RevisionMeta deliberately excludes markdown. History summaries can therefore
// be paged without decoding or returning old body text.
type RevisionMeta struct {
	ID         uuid.UUID     `json:"id"`
	RevisionNo int           `json:"revisionNo"`
	State      RevisionState `json:"state"`
	ChangedBy  uuid.UUID     `json:"changedBy"`
	Reason     string        `json:"reason,omitempty"`
	CreatedAt  time.Time     `json:"createdAt"`
	Title      string        `json:"title,omitempty"`
}

func historyBounds(page, size int) (int, int, int, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	maxInt := int(^uint(0) >> 1)
	if page-1 > maxInt/size {
		return 0, 0, 0, ErrInvalidInput
	}
	return page, size, (page - 1) * size, nil
}

func pageRevisionRows(tx *sql.Tx, table, parent string, page, size int, post bool) (Page, error) {
	page, size, offset, err := historyBounds(page, size)
	if err != nil {
		return Page{}, err
	}
	out := Page{Page: page, PageSize: size, Items: []RevisionMeta{}}
	if err := tx.QueryRow(`SELECT count(*) FROM `+table+` WHERE parent_id=$1 AND deleted_at IS NULL`, parent).Scan(&out.Total); err != nil {
		return Page{}, err
	}
	cols := `data->>'id',data->>'revisionNo',data->>'state',data->>'changedBy',coalesce(data->>'reason',''),data->>'createdAt',coalesce(data->>'title','')`
	_ = post
	rows, err := tx.Query(`SELECT `+cols+` FROM `+table+` WHERE parent_id=$1 AND deleted_at IS NULL ORDER BY (data->>'revisionNo')::integer DESC LIMIT $2 OFFSET $3`, parent, size, offset)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	items := []RevisionMeta{}
	for rows.Next() {
		var m RevisionMeta
		var id, actor, created string
		if err = rows.Scan(&id, &m.RevisionNo, &m.State, &actor, &m.Reason, &created, &m.Title); err != nil {
			return Page{}, err
		}
		if m.ID, err = uuid.Parse(id); err != nil {
			return Page{}, err
		}
		if m.ChangedBy, err = uuid.Parse(actor); err != nil {
			return Page{}, err
		}
		if m.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return Page{}, err
		}
		items = append(items, m)
	}
	if err = rows.Err(); err != nil {
		return Page{}, err
	}
	out.Items = items
	return out, nil
}

func postInTx(tx *sql.Tx, slug string) (Post, error) {
	var raw []byte
	err := tx.QueryRow(`SELECT data FROM content.posts WHERE data->>'slug'=$1 AND deleted_at IS NULL`, slug).Scan(&raw)
	if err == sql.ErrNoRows {
		return Post{}, ErrNotFound
	}
	var p Post
	if err == nil {
		err = json.Unmarshal(raw, &p)
	}
	return p, err
}
func postByIDInTx(tx *sql.Tx, id uuid.UUID) (Post, error) {
	var raw []byte
	err := tx.QueryRow(`SELECT data FROM content.posts WHERE id=$1 AND deleted_at IS NULL`, id.String()).Scan(&raw)
	if err == sql.ErrNoRows {
		return Post{}, ErrNotFound
	}
	var p Post
	if err == nil {
		err = json.Unmarshal(raw, &p)
	}
	return p, err
}
func discussionInTx(tx *sql.Tx, id uuid.UUID) (Discussion, error) {
	var raw []byte
	err := tx.QueryRow(`SELECT data FROM content.discussions WHERE id=$1 AND deleted_at IS NULL`, id.String()).Scan(&raw)
	if err == sql.ErrNoRows {
		return Discussion{}, ErrNotFound
	}
	var d Discussion
	if err == nil {
		err = json.Unmarshal(raw, &d)
	}
	return d, err
}
func replyInTx(tx *sql.Tx, id uuid.UUID, floor bool) (replyRow, error) {
	table := "content.comments"
	if floor {
		table = "content.floors"
	}
	var raw []byte
	err := tx.QueryRow(`SELECT data FROM `+table+` WHERE id=$1 AND deleted_at IS NULL`, id.String()).Scan(&raw)
	if err == sql.ErrNoRows {
		return replyRow{}, ErrNotFound
	}
	var row replyRow
	if err == nil {
		err = json.Unmarshal(raw, &row)
	}
	return row, err
}

func (s *Service) PostCurrent(actor uuid.UUID, slug string) (Post, error) {
	if s.db == nil {
		p, _, err := s.Post(actor, slug)
		return p, err
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Post{}, err
	}
	defer tx.Rollback()
	p, err := postInTx(tx, slug)
	if err != nil {
		return Post{}, err
	}
	if !s.canReadPostLocked(actor, &storedPost{Post: p}) {
		return Post{}, ErrNotFound
	}
	votes, err := queryPostVotesTx(context.Background(), tx, []uuid.UUID{p.ID}, actor)
	if err != nil {
		return Post{}, err
	}
	return p.withHydratedMeta(s.names, votes[p.ID]), nil
}

func (s *Service) DiscussionCurrent(actor, id uuid.UUID) (Discussion, error) {
	if s.db == nil {
		d, _, err := s.Discussion(actor, id)
		return d, err
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Discussion{}, err
	}
	defer tx.Rollback()
	d, err := discussionInTx(tx, id)
	if err != nil {
		return Discussion{}, err
	}
	if !s.canReadDiscussionLocked(actor, &storedDiscussion{Discussion: d}) {
		return Discussion{}, ErrNotFound
	}
	return d.withHydratedMeta(s.names), nil
}

func (s *Service) PostRevisionPage(actor uuid.UUID, slug string, page, size int) (Page, error) {
	if s.db == nil {
		p, revs, err := s.Post(actor, slug)
		if err != nil {
			return Page{}, err
		}
		if p.AuthorID != actor {
			return Page{}, ErrForbidden
		}
		return memoryPostRevisionPage(revs, page, size)
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()
	p, err := postInTx(tx, slug)
	if err != nil {
		return Page{}, err
	}
	if !s.canReadPostLocked(actor, &storedPost{Post: p}) {
		return Page{}, ErrNotFound
	}
	if p.AuthorID != actor {
		return Page{}, ErrForbidden
	}
	return pageRevisionRows(tx, "content.post_revisions", p.ID.String(), page, size, true)
}
func (s *Service) PostRevisionNumber(actor uuid.UUID, slug string, n int) (PostRevision, error) {
	if s.db == nil {
		p, revs, err := s.Post(actor, slug)
		if err != nil {
			return PostRevision{}, err
		}
		if p.AuthorID != actor {
			return PostRevision{}, ErrForbidden
		}
		for _, r := range revs {
			if r.RevisionNo == n {
				return r, nil
			}
		}
		return PostRevision{}, ErrNotFound
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return PostRevision{}, err
	}
	defer tx.Rollback()
	p, err := postInTx(tx, slug)
	if err != nil {
		return PostRevision{}, err
	}
	if !s.canReadPostLocked(actor, &storedPost{Post: p}) {
		return PostRevision{}, ErrNotFound
	}
	if p.AuthorID != actor {
		return PostRevision{}, ErrForbidden
	}
	var raw []byte
	err = tx.QueryRow(`SELECT data FROM content.post_revisions WHERE parent_id=$1 AND data->>'revisionNo'=$2 AND deleted_at IS NULL`, p.ID.String(), fmt.Sprint(n)).Scan(&raw)
	if err == sql.ErrNoRows {
		return PostRevision{}, ErrNotFound
	}
	var out PostRevision
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}
func (s *Service) DiscussionRevisionPage(actor, id uuid.UUID, page, size int) (Page, error) {
	if s.db == nil {
		_, revs, err := s.Discussion(actor, id)
		if err != nil {
			return Page{}, err
		}
		return memoryDiscussionRevisionPage(revs, page, size)
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()
	d, err := discussionInTx(tx, id)
	if err != nil {
		return Page{}, err
	}
	if !s.canReadDiscussionLocked(actor, &storedDiscussion{Discussion: d}) {
		return Page{}, ErrNotFound
	}
	return pageRevisionRows(tx, "content.discussion_revisions", id.String(), page, size, false)
}
func (s *Service) DiscussionRevisionNumber(actor, id uuid.UUID, n int) (DiscussionRevision, error) {
	if s.db == nil {
		_, revs, err := s.Discussion(actor, id)
		if err != nil {
			return DiscussionRevision{}, err
		}
		for _, r := range revs {
			if r.RevisionNo == n {
				return r, nil
			}
		}
		return DiscussionRevision{}, ErrNotFound
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return DiscussionRevision{}, err
	}
	defer tx.Rollback()
	d, err := discussionInTx(tx, id)
	if err != nil {
		return DiscussionRevision{}, err
	}
	if !s.canReadDiscussionLocked(actor, &storedDiscussion{Discussion: d}) {
		return DiscussionRevision{}, ErrNotFound
	}
	var raw []byte
	err = tx.QueryRow(`SELECT data FROM content.discussion_revisions WHERE parent_id=$1 AND data->>'revisionNo'=$2 AND deleted_at IS NULL`, id.String(), fmt.Sprint(n)).Scan(&raw)
	if err == sql.ErrNoRows {
		return DiscussionRevision{}, ErrNotFound
	}
	var out DiscussionRevision
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}
func (s *Service) ReplyRevisionPage(actor, id uuid.UUID, floor bool, page, size int) (Page, error) {
	if s.db == nil {
		var items []ReplyRevision
		var err error
		if floor {
			items, err = s.FloorRevisions(actor, id)
		} else {
			items, err = s.CommentRevisions(actor, id)
		}
		if err != nil {
			return Page{}, err
		}
		return memoryReplyRevisionPage(items, page, size)
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()
	row, err := replyInTx(tx, id, floor)
	if err != nil {
		return Page{}, err
	}
	allowed, err := s.replyParentReadable(tx, actor, row.TargetID, floor)
	if err != nil {
		return Page{}, err
	}
	if !allowed {
		return Page{}, ErrForbidden
	}
	table := "content.comment_revisions"
	if floor {
		table = "content.floor_revisions"
	}
	return pageRevisionRows(tx, table, id.String(), page, size, false)
}
func (s *Service) ReplyRevisionNumber(actor, id uuid.UUID, floor bool, n int) (ReplyRevision, error) {
	if s.db == nil {
		var items []ReplyRevision
		var err error
		if floor {
			items, err = s.FloorRevisions(actor, id)
		} else {
			items, err = s.CommentRevisions(actor, id)
		}
		if err != nil {
			return ReplyRevision{}, err
		}
		for _, r := range items {
			if r.RevisionNo == n {
				return r, nil
			}
		}
		return ReplyRevision{}, ErrNotFound
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return ReplyRevision{}, err
	}
	defer tx.Rollback()
	row, err := replyInTx(tx, id, floor)
	if err != nil {
		return ReplyRevision{}, err
	}
	allowed, err := s.replyParentReadable(tx, actor, row.TargetID, floor)
	if err != nil {
		return ReplyRevision{}, err
	}
	if !allowed {
		return ReplyRevision{}, ErrForbidden
	}
	table := "content.comment_revisions"
	if floor {
		table = "content.floor_revisions"
	}
	var raw []byte
	err = tx.QueryRow(`SELECT data FROM `+table+` WHERE parent_id=$1 AND data->>'revisionNo'=$2 AND deleted_at IS NULL`, id.String(), fmt.Sprint(n)).Scan(&raw)
	if err == sql.ErrNoRows {
		return ReplyRevision{}, ErrNotFound
	}
	var out ReplyRevision
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}

func (s *Service) replyParentReadable(tx *sql.Tx, actor, target uuid.UUID, floor bool) (bool, error) {
	if floor {
		d, err := discussionInTx(tx, target)
		if err != nil {
			return false, err
		}
		return s.canReadDiscussionLocked(actor, &storedDiscussion{Discussion: d}), nil
	}
	p, err := postByIDInTx(tx, target)
	if err != nil {
		return false, err
	}
	return s.canReadPostLocked(actor, &storedPost{Post: p}), nil
}

func memoryPostRevisionPage(revs []PostRevision, page, size int) (Page, error) {
	page, size, offset, err := historyBounds(page, size)
	if err != nil {
		return Page{}, err
	}
	m := make([]RevisionMeta, 0, len(revs))
	for _, r := range revs {
		m = append(m, RevisionMeta{ID: r.ID, RevisionNo: r.RevisionNo, State: r.State, ChangedBy: r.ChangedBy, Reason: r.Reason, CreatedAt: r.CreatedAt, Title: r.Title})
	}
	return pageMetaMemory(m, page, size, offset), nil
}
func memoryDiscussionRevisionPage(revs []DiscussionRevision, page, size int) (Page, error) {
	page, size, offset, err := historyBounds(page, size)
	if err != nil {
		return Page{}, err
	}
	m := make([]RevisionMeta, 0, len(revs))
	for _, r := range revs {
		m = append(m, RevisionMeta{ID: r.ID, RevisionNo: r.RevisionNo, State: r.State, ChangedBy: r.ChangedBy, Reason: r.Reason, CreatedAt: r.CreatedAt, Title: r.Title})
	}
	return pageMetaMemory(m, page, size, offset), nil
}
func memoryReplyRevisionPage(revs []ReplyRevision, page, size int) (Page, error) {
	page, size, offset, err := historyBounds(page, size)
	if err != nil {
		return Page{}, err
	}
	m := make([]RevisionMeta, 0, len(revs))
	for _, r := range revs {
		m = append(m, RevisionMeta{ID: r.ID, RevisionNo: r.RevisionNo, State: r.State, ChangedBy: r.ChangedBy, Reason: r.Reason, CreatedAt: r.CreatedAt})
	}
	return pageMetaMemory(m, page, size, offset), nil
}
func pageMetaMemory(items []RevisionMeta, page, size, offset int) Page {
	for i := 0; i < len(items); i++ {
		for j := i + 1; j < len(items); j++ {
			if items[j].RevisionNo > items[i].RevisionNo {
				items[i], items[j] = items[j], items[i]
			}
		}
	}
	total := len(items)
	start := offset
	if start > total {
		start = total
	}
	end := start + size
	if end > total {
		end = total
	}
	return Page{Items: items[start:end], Total: total, Page: page, PageSize: size}
}

// ReplyBelongsTo verifies the resource path's parent against the immutable
// reply target. Call it before serving an ID-addressed reply beneath a parent
// route so the URL cannot be used to cross resource boundaries.
func (s *Service) ReplyBelongsTo(id, target uuid.UUID, floor bool) error {
	if s.db == nil {
		store := &s.commentStore
		if floor {
			store = &s.floorStore
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		row := store.items[id]
		if row == nil || row.targetID != target {
			return ErrNotFound
		}
		return nil
	}
	table := "content.comments"
	if floor {
		table = "content.floors"
	}
	var raw []byte
	err := s.db.QueryRow(`SELECT data FROM `+table+` WHERE id=$1 AND deleted_at IS NULL`, id.String()).Scan(&raw)
	if err == sql.ErrNoRows {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var row replyRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return err
	}
	if row.TargetID != target {
		return ErrNotFound
	}
	return nil
}
