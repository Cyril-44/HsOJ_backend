package content

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// SQL reply list reads keep search/count/paging inside PostgreSQL and only
// decode the requested page. The unit of visibility is always the parent.
func (s *Service) listRepliesSQL(actor, targetID uuid.UUID, isFloor bool, query ListQuery) (Page, error) {
	if query.Page == 0 && query.PageSize == 0 && query.Cursor == "" {
		query.Page = 1
		query.PageSize = defaultPageSize
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()
	var allowed bool
	if isFloor {
		var raw []byte
		err = tx.QueryRow(`SELECT data FROM content.discussions WHERE id=$1 AND deleted_at IS NULL`, targetID.String()).Scan(&raw)
		if err == nil {
			var d Discussion
			err = json.Unmarshal(raw, &d)
			if err == nil {
				allowed = s.canReadDiscussionLocked(actor, &storedDiscussion{Discussion: d})
			}
		}
	} else {
		var raw []byte
		err = tx.QueryRow(`SELECT data FROM content.posts WHERE id=$1 AND deleted_at IS NULL`, targetID.String()).Scan(&raw)
		if err == nil {
			var p Post
			err = json.Unmarshal(raw, &p)
			if err == nil {
				allowed = s.canReadPostLocked(actor, &storedPost{Post: p})
			}
		}
	}
	if err == sql.ErrNoRows {
		return Page{}, ErrNotFound
	}
	if err != nil {
		return Page{}, err
	}
	if !allowed {
		return Page{}, ErrForbidden
	}
	query, offset, err := normalizeListQuery(query)
	if err != nil {
		return Page{}, err
	}
	if query.Sort != "floor" && query.Sort != "createdAt" {
		return Page{}, ErrInvalidInput
	}
	if query.View == "" {
		query.View = "linear"
	}
	if query.View != "linear" && query.View != "tree" {
		return Page{}, ErrInvalidInput
	}
	if query.View == "tree" && query.Q == "" && query.ParentID == nil {
		query.ParentID = ptrUUID(uuid.Nil)
	}
	table := "content.comments"
	if isFloor {
		table = "content.floors"
	}
	where := []string{"r.parent_id=$1", "r.deleted_at IS NULL", "r.data->'reply'->>'state'='active'"}
	args := []any{targetID.String()}
	add := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if query.AuthorID != uuid.Nil {
		where = append(where, "r.data->'reply'->>'authorId'="+add(query.AuthorID.String()))
	}
	if query.ParentID != nil {
		where = append(where, "r.data->'reply'->>'parentId'="+add(query.ParentID.String()))
	}
	if query.Q != "" {
		where = append(where, "strpos(lower(r.data->'reply'->>'body'),lower("+add(query.Q)+"))>0")
	}
	clause := strings.Join(where, " AND ")
	var total int
	if err = tx.QueryRow(`SELECT count(*) FROM `+table+` r WHERE `+clause, args...).Scan(&total); err != nil {
		return Page{}, err
	}
	order := "(r.data->'reply'->>'floor')::int"
	if query.Sort == "createdAt" {
		order = "r.data->'reply'->>'createdAt'"
	}
	direction := "ASC"
	if query.Order == "desc" {
		direction = "DESC"
	}
	selectArgs := append([]any(nil), args...)
	selectArgs = append(selectArgs, query.Limit, offset)
	limitArg, offsetArg := fmt.Sprintf("$%d", len(args)+1), fmt.Sprintf("$%d", len(args)+2)
	rows, err := tx.Query(`SELECT r.data,(SELECT count(*) FROM `+table+` c WHERE c.parent_id=r.parent_id AND c.deleted_at IS NULL AND c.data->'reply'->>'state'='active' AND c.data->'reply'->>'parentId'=r.data->'reply'->>'id'),p.data->'reply'->>'id',p.data->'reply'->>'floor',p.data->'reply'->>'authorId' FROM `+table+` r LEFT JOIN `+table+` p ON p.parent_id=r.parent_id AND p.id=r.data->'reply'->>'parentId' AND p.data->'reply'->>'state'='active' WHERE `+clause+` ORDER BY `+order+` `+direction+`,r.id `+direction+` LIMIT `+limitArg+` OFFSET `+offsetArg, selectArgs...)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	items := []ReplyView{}
	replyIDs := []uuid.UUID{}
	for rows.Next() {
		var raw []byte
		var children int
		var parentID, parentFloor, parentAuthor sql.NullString
		if err = rows.Scan(&raw, &children, &parentID, &parentFloor, &parentAuthor); err != nil {
			return Page{}, err
		}
		var row replyRow
		if err = json.Unmarshal(raw, &row); err != nil {
			return Page{}, err
		}
		displayName, authorRole, authorTags := applyAuthorMeta(s.names, row.Reply.AuthorID)
		v := ReplyView{
			Reply:             row.Reply,
			AuthorDisplayName: displayName,
			AuthorRole:        authorRole,
			AuthorTags:        authorTags,
			Reactions:         []ReactionSummary{},
			ChildCount:        children,
		}
		if parentID.Valid {
			pid, e1 := uuid.Parse(parentID.String)
			floorNo, e2 := strconv.Atoi(parentFloor.String)
			author, e3 := uuid.Parse(parentAuthor.String)
			if e1 != nil || e2 != nil || e3 != nil {
				return Page{}, ErrInvalidInput
			}
			v.Parent = &ReplyParentView{ID: pid, Floor: floorNo, AuthorID: author, AuthorDisplayName: s.names.DisplayName(author)}
		}
		items = append(items, v)
		replyIDs = append(replyIDs, v.ID)
	}
	if err = rows.Err(); err != nil {
		return Page{}, err
	}
	if err = rows.Close(); err != nil {
		return Page{}, err
	}
	kind := ReactionTargetComment
	if isFloor {
		kind = ReactionTargetFloor
	}
	reactions, err := queryReplyReactionsTx(context.Background(), tx, kind, replyIDs, actor)
	if err != nil {
		return Page{}, err
	}
	for i := range items {
		if list := reactions[items[i].ID]; list != nil {
			items[i].Reactions = list
		}
	}
	next := ""
	if offset+len(items) < total {
		next = encodeCursor(offset + len(items))
	}
	return Page{Items: items, Total: total, Page: query.Page, PageSize: query.PageSize, NextCursor: next}, nil
}

func (s *Service) resolvePostID(slug string) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.db.QueryRow(`SELECT id FROM content.posts WHERE data->>'slug'=$1 AND deleted_at IS NULL`, slug).Scan(&id)
	if err == sql.ErrNoRows {
		return uuid.Nil, ErrNotFound
	}
	return id, err
}

func (s *Service) replySQL(actor, id uuid.UUID, isFloor bool) (ReplyView, error) {
	table := "content.comments"
	parentTable := "content.posts"
	if isFloor {
		table = "content.floors"
		parentTable = "content.discussions"
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return ReplyView{}, err
	}
	defer tx.Rollback()
	var raw []byte
	var targetID uuid.UUID
	err = tx.QueryRow(`SELECT data->>'targetId',data FROM `+table+` WHERE id=$1 AND deleted_at IS NULL`, id.String()).Scan(&targetID, &raw)
	if err == sql.ErrNoRows {
		return ReplyView{}, ErrNotFound
	}
	if err != nil {
		return ReplyView{}, err
	}
	var row replyRow
	if err = json.Unmarshal(raw, &row); err != nil {
		return ReplyView{}, err
	}
	var parentRaw []byte
	if err = tx.QueryRow(`SELECT data FROM `+parentTable+` WHERE id=$1 AND deleted_at IS NULL`, targetID.String()).Scan(&parentRaw); err == sql.ErrNoRows {
		return ReplyView{}, ErrNotFound
	} else if err != nil {
		return ReplyView{}, err
	}
	allowed := false
	if isFloor {
		var d Discussion
		if err = json.Unmarshal(parentRaw, &d); err != nil {
			return ReplyView{}, err
		}
		allowed = s.canReadDiscussionLocked(actor, &storedDiscussion{Discussion: d})
	} else {
		var p Post
		if err = json.Unmarshal(parentRaw, &p); err != nil {
			return ReplyView{}, err
		}
		allowed = s.canReadPostLocked(actor, &storedPost{Post: p})
	}
	if !allowed {
		return ReplyView{}, ErrForbidden
	}
	var childCount int
	if err = tx.QueryRow(`SELECT count(*) FROM `+table+` WHERE parent_id=$1 AND deleted_at IS NULL AND data->'reply'->>'state'='active' AND data->'reply'->>'parentId'=$2`, targetID.String(), id.String()).Scan(&childCount); err != nil {
		return ReplyView{}, err
	}
	displayName, authorRole, authorTags := applyAuthorMeta(s.names, row.Reply.AuthorID)
	v := ReplyView{
		Reply:             row.Reply,
		AuthorDisplayName: displayName,
		AuthorRole:        authorRole,
		AuthorTags:        authorTags,
		Reactions:         []ReactionSummary{},
		ChildCount:        childCount,
	}
	kind := ReactionTargetComment
	if isFloor {
		kind = ReactionTargetFloor
	}
	reactions, err := queryReplyReactionsTx(context.Background(), tx, kind, []uuid.UUID{id}, actor)
	if err != nil {
		return ReplyView{}, err
	}
	if list := reactions[id]; list != nil {
		v.Reactions = list
	}
	if row.Reply.ParentID != uuid.Nil {
		var parentID, parentFloor, parentAuthor string
		if err = tx.QueryRow(`SELECT data->'reply'->>'id',data->'reply'->>'floor',data->'reply'->>'authorId' FROM `+table+` WHERE parent_id=$1 AND id=$2 AND deleted_at IS NULL AND data->'reply'->>'state'='active'`, targetID.String(), row.Reply.ParentID.String()).Scan(&parentID, &parentFloor, &parentAuthor); err == nil {
			pid, e1 := uuid.Parse(parentID)
			floorNo, e2 := strconv.Atoi(parentFloor)
			author, e3 := uuid.Parse(parentAuthor)
			if e1 != nil || e2 != nil || e3 != nil {
				return ReplyView{}, ErrInvalidInput
			}
			v.Parent = &ReplyParentView{ID: pid, Floor: floorNo, AuthorID: author, AuthorDisplayName: s.names.DisplayName(author)}
		} else if err != sql.ErrNoRows {
			return ReplyView{}, err
		}
	}
	return v, nil
}
