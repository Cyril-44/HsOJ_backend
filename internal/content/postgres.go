package content

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

type replyRow struct {
	Reply    Reply     `json:"reply"`
	TeamID   uuid.UUID `json:"teamId,omitzero"`
	TargetID uuid.UUID `json:"targetId"`
}

func (s *Service) UseDatabase(db *sql.DB) error {
	var ready bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM content.posts)`).Scan(&ready); err != nil {
		return err
	}
	s.db = db
	s.posts = nil
	s.postBySlug = nil
	s.discussions = nil
	s.operations = nil
	s.commentStore = replyStore{}
	s.floorStore = replyStore{}
	return nil
}

func (s *Service) runDatabase(scope string, actor uuid.UUID, write bool, action, reason string, run func(*Service) error) error {
	return s.runDatabaseContext(context.Background(), scope, actor, write, action, reason, run)
}

func (s *Service) runDatabaseContext(ctx context.Context, scope string, actor uuid.UUID, write bool, action, reason string, run func(*Service) error) error {
	u, err := store.BeginUnit(s.db, ctx, write, actor, action, reason)
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	next := NewService(s.permissions, s.names)
	next.transaction = u.Tx
	load := func(table, scope string, decode func(store.Row) error) error {
		rows, err := u.Load(table, scope)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := decode(r); err != nil {
				return fmt.Errorf("decode %s: %w", table, err)
			}
		}
		return nil
	}
	subjectScope := scope
	if scope != "" {
		if _, err := uuid.Parse(scope); err != nil {
			err = u.Tx.QueryRow(`SELECT id FROM content.posts WHERE data->>'slug'=$1 AND deleted_at IS NULL`, scope).Scan(&subjectScope)
			if err == sql.ErrNoRows {
				subjectScope = "__missing__"
			} else if err != nil {
				return err
			}
		}
		for _, table := range []string{"content.comments", "content.floors"} {
			if err := load(table, subjectScope, func(row store.Row) error {
				if row.ID == subjectScope {
					subjectScope = row.Parent
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	if err := load("content.posts", subjectScope, func(row store.Row) error {
		p, err := store.DecodeRow[Post](row)
		if err != nil {
			return err
		}
		next.posts[p.ID] = &storedPost{Post: p}
		next.postBySlug[p.Slug] = p.ID
		return nil
	}); err != nil {
		return err
	}
	if err := load("content.discussions", subjectScope, func(row store.Row) error {
		d, err := store.DecodeRow[Discussion](row)
		if err != nil {
			return err
		}
		next.discussions[d.ID] = &storedDiscussion{Discussion: d}
		return nil
	}); err != nil {
		return err
	}
	for _, table := range []string{"content.comments", "content.floors"} {
		target := &next.commentStore
		if table == "content.floors" {
			target = &next.floorStore
		}
		if err := load(table, subjectScope, func(row store.Row) error {
			value, err := store.DecodeRow[replyRow](row)
			if err != nil {
				return err
			}
			reply := &storedReply{Reply: value.Reply, teamID: value.TeamID, targetID: value.TargetID}
			target.items[reply.ID] = reply
			target.order[reply.targetID] = append(target.order[reply.targetID], reply.ID)
			if reply.Floor > target.nextFloor[reply.targetID] {
				target.nextFloor[reply.targetID] = reply.Floor
			}
			if reply.State == StateActive {
				target.counts[reply.targetID]++
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for id, p := range next.posts {
		if err := load("content.post_revisions", id.String(), func(row store.Row) error {
			value, err := store.DecodeRow[PostRevision](row)
			if err != nil {
				return err
			}
			p.revisions = append(p.revisions, value)
			return nil
		}); err != nil {
			return err
		}
		sort.Slice(p.revisions, func(i, j int) bool { return p.revisions[i].RevisionNo < p.revisions[j].RevisionNo })
	}
	for id, d := range next.discussions {
		if err := load("content.discussion_revisions", id.String(), func(row store.Row) error {
			value, err := store.DecodeRow[DiscussionRevision](row)
			if err != nil {
				return err
			}
			d.revisions = append(d.revisions, value)
			return nil
		}); err != nil {
			return err
		}
		sort.Slice(d.revisions, func(i, j int) bool { return d.revisions[i].RevisionNo < d.revisions[j].RevisionNo })
	}
	for _, target := range []*replyStore{&next.commentStore, &next.floorStore} {
		table := "content.comment_revisions"
		if target.entityType == EntityDiscussionPost {
			table = "content.floor_revisions"
		}
		for id, reply := range target.items {
			if err := load(table, id.String(), func(row store.Row) error {
				value, err := store.DecodeRow[ReplyRevision](row)
				if err != nil {
					return err
				}
				reply.revisions = append(reply.revisions, value)
				return nil
			}); err != nil {
				return err
			}
			sort.Slice(reply.revisions, func(i, j int) bool { return reply.revisions[i].RevisionNo < reply.revisions[j].RevisionNo })
		}
		for id, order := range target.order {
			sort.Slice(order, func(i, j int) bool { return target.items[order[i]].Floor < target.items[order[j]].Floor })
			target.order[id] = order
		}
	}
	if err := load("content.operations", "", func(row store.Row) error {
		entityID, err := uuid.Parse(row.Parent)
		if err != nil {
			return err
		}
		if next.posts[entityID] == nil && next.discussions[entityID] == nil && next.commentStore.items[entityID] == nil && next.floorStore.items[entityID] == nil {
			u.Ignore(row)
			return nil
		}
		value, err := store.DecodeRow[Operation](row)
		if err != nil {
			return err
		}
		next.operations = append(next.operations, value)
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(next.operations, func(i, j int) bool { return next.operations[i].OccurredAt.Before(next.operations[j].OccurredAt) })
	if err := run(next); err != nil {
		return err
	}
	if !write {
		return nil
	}
	return u.Save(next.databaseRows())
}

func (s *Service) databaseRows() []store.Row {
	rows := []store.Row{}
	add := func(table, parent, id string, value any) { rows = append(rows, store.NewRow(table, parent, id, value)) }
	for id, p := range s.posts {
		add("content.posts", "", id.String(), p.Post.persisted())
		for _, r := range p.revisions {
			add("content.post_revisions", id.String(), r.ID.String(), r)
		}
	}
	for id, d := range s.discussions {
		add("content.discussions", "", id.String(), d.Discussion.persisted())
		for _, r := range d.revisions {
			add("content.discussion_revisions", id.String(), r.ID.String(), r)
		}
	}
	for _, target := range []*replyStore{&s.commentStore, &s.floorStore} {
		table, revisionTable := "content.comments", "content.comment_revisions"
		if target.entityType == EntityDiscussionPost {
			table, revisionTable = "content.floors", "content.floor_revisions"
		}
		for id, reply := range target.items {
			add(table, reply.targetID.String(), id.String(), replyRow{reply.Reply, reply.teamID, reply.targetID})
			for _, r := range reply.revisions {
				add(revisionTable, id.String(), r.ID.String(), r)
			}
		}
	}
	for _, operation := range s.operations {
		add("content.operations", operation.EntityID.String(), operation.ID.String(), operation)
	}
	return rows
}
