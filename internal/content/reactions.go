package content

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	ReactionTargetComment = "comment"
	ReactionTargetFloor   = "floor"
)

const (
	VoteNone    = "none"
	VoteLike    = "like"
	VoteDislike = "dislike"
)

var allowedReactionEmojis = map[string]bool{
	"👍": true, "👎": true, "❤️": true, "😂": true, "😮": true, "😢": true,
	"🎉": true, "🚀": true, "🔥": true, "👀": true, "💯": true, "👏": true,
	"🤔": true, "🙏": true, "✨": true, "⚡": true, "💪": true, "🤝": true,
	"🥳": true, "😎": true, "😭": true, "🤯": true, "✅": true, "❌": true,
}

func validReactionEmoji(emoji string) bool {
	return allowedReactionEmojis[emoji]
}

func normalizeVote(raw string) (string, bool) {
	v := strings.TrimSpace(strings.ToLower(raw))
	switch v {
	case "", VoteNone:
		return VoteNone, true
	case VoteLike:
		return VoteLike, true
	case VoteDislike:
		return VoteDislike, true
	default:
		return "", false
	}
}

type ReactionSummary struct {
	Emoji   string `json:"emoji"`
	Count   int    `json:"count"`
	Reacted bool   `json:"reacted"`
}

type PostVoteSummary struct {
	LikeCount    int    `json:"likeCount"`
	DislikeCount int    `json:"dislikeCount"`
	MyVote       string `json:"myVote"`
}

func (store *replyStore) setReactionLocked(replyID, actor uuid.UUID, emoji string, reacted bool) {
	if store.reactions == nil {
		store.reactions = map[uuid.UUID]map[string]map[uuid.UUID]time.Time{}
	}
	byEmoji := store.reactions[replyID]
	if reacted {
		if byEmoji == nil {
			byEmoji = map[string]map[uuid.UUID]time.Time{}
			store.reactions[replyID] = byEmoji
		}
		users := byEmoji[emoji]
		if users == nil {
			users = map[uuid.UUID]time.Time{}
			byEmoji[emoji] = users
		}
		if _, exists := users[actor]; !exists {
			users[actor] = time.Now().UTC()
		}
		return
	}
	if byEmoji == nil {
		return
	}
	users := byEmoji[emoji]
	if users == nil {
		return
	}
	delete(users, actor)
	if len(users) == 0 {
		delete(byEmoji, emoji)
	}
	if len(byEmoji) == 0 {
		delete(store.reactions, replyID)
	}
}

func (store *replyStore) reactionsForLocked(replyID, actor uuid.UUID) []ReactionSummary {
	byEmoji := store.reactions[replyID]
	if len(byEmoji) == 0 {
		return []ReactionSummary{}
	}
	type rankedReaction struct {
		summary ReactionSummary
		firstAt time.Time
	}
	items := make([]rankedReaction, 0, len(byEmoji))
	for emoji, users := range byEmoji {
		if len(users) == 0 {
			continue
		}
		var firstAt time.Time
		reacted := false
		for userID, at := range users {
			if firstAt.IsZero() || at.Before(firstAt) {
				firstAt = at
			}
			if userID == actor {
				reacted = true
			}
		}
		items = append(items, rankedReaction{
			summary: ReactionSummary{Emoji: emoji, Count: len(users), Reacted: reacted},
			firstAt: firstAt,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].summary.Count != items[j].summary.Count {
			return items[i].summary.Count > items[j].summary.Count
		}
		if !items[i].firstAt.Equal(items[j].firstAt) {
			return items[i].firstAt.Before(items[j].firstAt)
		}
		return items[i].summary.Emoji < items[j].summary.Emoji
	})
	out := make([]ReactionSummary, len(items))
	for i := range items {
		out[i] = items[i].summary
	}
	return out
}

func (s *Service) SetCommentReaction(actor, commentID uuid.UUID, emoji string, reacted bool) ([]ReactionSummary, error) {
	return s.setReplyReaction(actor, commentID, false, emoji, reacted)
}

func (s *Service) SetFloorReaction(actor, floorID uuid.UUID, emoji string, reacted bool) ([]ReactionSummary, error) {
	return s.setReplyReaction(actor, floorID, true, emoji, reacted)
}

func (s *Service) setReplyReaction(actor, replyID uuid.UUID, floor bool, emoji string, reacted bool) ([]ReactionSummary, error) {
	if actor == uuid.Nil || !validReactionEmoji(emoji) {
		return nil, ErrInvalidInput
	}
	if s.db != nil {
		return s.setReplyReactionSQL(actor, replyID, floor, emoji, reacted)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	store := &s.commentStore
	if floor {
		store = &s.floorStore
	}
	stored, ok := store.items[replyID]
	if !ok || stored.DeletedAt != nil || stored.State != StateActive {
		return nil, ErrNotFound
	}
	if floor {
		thread, ok := s.discussions[stored.targetID]
		if !ok || thread.DeletedAt != nil {
			return nil, ErrNotFound
		}
		if !s.canReadDiscussionLocked(actor, thread) {
			return nil, ErrForbidden
		}
		if thread.IsLocked {
			return nil, ErrLocked
		}
	} else {
		post, ok := s.posts[stored.targetID]
		if !ok || post.DeletedAt != nil {
			return nil, ErrNotFound
		}
		if !s.canReadPostLocked(actor, post) {
			return nil, ErrForbidden
		}
		if post.CommentsLocked {
			return nil, ErrCommentsLocked
		}
	}
	store.setReactionLocked(replyID, actor, emoji, reacted)
	return store.reactionsForLocked(replyID, actor), nil
}

func (s *Service) setReplyReactionSQL(actor, replyID uuid.UUID, floor bool, emoji string, reacted bool) ([]ReactionSummary, error) {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	table := "content.comments"
	kind := ReactionTargetComment
	if floor {
		table = "content.floors"
		kind = ReactionTargetFloor
	}
	var raw []byte
	var targetID uuid.UUID
	err = tx.QueryRowContext(ctx, `SELECT data->>'targetId',data FROM `+table+` WHERE id=$1 AND deleted_at IS NULL`, replyID.String()).Scan(&targetID, &raw)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var row replyRow
	if err = json.Unmarshal(raw, &row); err != nil {
		return nil, err
	}
	if row.Reply.DeletedAt != nil || row.Reply.State != StateActive {
		return nil, ErrNotFound
	}
	if floor {
		d, err := discussionInTx(tx, targetID)
		if err != nil {
			return nil, err
		}
		if d.DeletedAt != nil {
			return nil, ErrNotFound
		}
		if !s.canReadDiscussionLocked(actor, &storedDiscussion{Discussion: d}) {
			return nil, ErrForbidden
		}
		if d.IsLocked {
			return nil, ErrLocked
		}
	} else {
		p, err := postByIDInTx(tx, targetID)
		if err != nil {
			return nil, err
		}
		if p.DeletedAt != nil {
			return nil, ErrNotFound
		}
		if !s.canReadPostLocked(actor, &storedPost{Post: p}) {
			return nil, ErrForbidden
		}
		if p.CommentsLocked {
			return nil, ErrCommentsLocked
		}
	}
	if reacted {
		_, err = tx.ExecContext(ctx, `INSERT INTO content.reply_reactions(target_kind,reply_id,user_id,emoji,active,created_at,updated_at)
 VALUES($1,$2,$3,$4,true,now(),now())
 ON CONFLICT(target_kind,reply_id,user_id,emoji)
 DO UPDATE SET created_at=CASE WHEN content.reply_reactions.active THEN content.reply_reactions.created_at ELSE now() END,active=true,updated_at=now()`, kind, replyID, actor, emoji)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE content.reply_reactions SET active=false,updated_at=now() WHERE target_kind=$1 AND reply_id=$2 AND user_id=$3 AND emoji=$4 AND active=true`, kind, replyID, actor, emoji)
	}
	if err != nil {
		return nil, err
	}
	summaries, err := queryReplyReactionsTx(ctx, tx, kind, []uuid.UUID{replyID}, actor)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if list := summaries[replyID]; list != nil {
		return list, nil
	}
	return []ReactionSummary{}, nil
}

type sqlQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func queryReplyReactionsTx(ctx context.Context, tx sqlQuerier, kind string, replyIDs []uuid.UUID, actor uuid.UUID) (map[uuid.UUID][]ReactionSummary, error) {
	out := make(map[uuid.UUID][]ReactionSummary, len(replyIDs))
	if len(replyIDs) == 0 {
		return out, nil
	}
	rawIDs := make([]string, len(replyIDs))
	for i, id := range replyIDs {
		rawIDs[i] = id.String()
	}
	idsJSON, err := json.Marshal(rawIDs)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT reply_id,emoji,count(*)::int,bool_or(user_id=$3)
 FROM content.reply_reactions
 WHERE target_kind=$1 AND reply_id=ANY(ARRAY(SELECT (jsonb_array_elements_text($2::jsonb))::uuid)) AND active=true
 GROUP BY reply_id,emoji
 ORDER BY reply_id,count(*) DESC,min(created_at) ASC,emoji ASC`, kind, string(idsJSON), actor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var replyID uuid.UUID
		var item ReactionSummary
		if err := rows.Scan(&replyID, &item.Emoji, &item.Count, &item.Reacted); err != nil {
			return nil, err
		}
		out[replyID] = append(out[replyID], item)
	}
	return out, rows.Err()
}

func (s *Service) postVoteSummaryLocked(postID, actor uuid.UUID) PostVoteSummary {
	var out PostVoteSummary
	votes := s.postVotes[postID]
	for userID, vote := range votes {
		switch vote {
		case VoteLike:
			out.LikeCount++
			if userID == actor {
				out.MyVote = VoteLike
			}
		case VoteDislike:
			out.DislikeCount++
			if userID == actor {
				out.MyVote = VoteDislike
			}
		}
	}
	return out
}

func (s *Service) SetPostVote(actor uuid.UUID, slug, rawVote string) (PostVoteSummary, error) {
	vote, ok := normalizeVote(rawVote)
	if actor == uuid.Nil || !ok {
		return PostVoteSummary{}, ErrInvalidInput
	}
	if s.db != nil {
		return s.setPostVoteSQL(actor, slug, vote)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return PostVoteSummary{}, err
	}
	if stored.DeletedAt != nil {
		return PostVoteSummary{}, ErrNotFound
	}
	if !s.canReadPostLocked(actor, stored) {
		return PostVoteSummary{}, ErrForbidden
	}
	if s.postVotes == nil {
		s.postVotes = map[uuid.UUID]map[uuid.UUID]string{}
	}
	if vote == VoteNone {
		if m := s.postVotes[stored.ID]; m != nil {
			delete(m, actor)
			if len(m) == 0 {
				delete(s.postVotes, stored.ID)
			}
		}
	} else {
		if s.postVotes[stored.ID] == nil {
			s.postVotes[stored.ID] = map[uuid.UUID]string{}
		}
		s.postVotes[stored.ID][actor] = vote
	}
	return s.postVoteSummaryLocked(stored.ID, actor), nil
}

func (s *Service) setPostVoteSQL(actor uuid.UUID, slug, vote string) (PostVoteSummary, error) {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PostVoteSummary{}, err
	}
	defer tx.Rollback()
	p, err := postInTx(tx, slug)
	if err != nil {
		return PostVoteSummary{}, err
	}
	if p.DeletedAt != nil {
		return PostVoteSummary{}, ErrNotFound
	}
	if !s.canReadPostLocked(actor, &storedPost{Post: p}) {
		return PostVoteSummary{}, ErrForbidden
	}
	if vote == VoteNone {
		_, err = tx.ExecContext(ctx, `UPDATE content.post_votes SET vote='none',updated_at=now() WHERE post_id=$1 AND user_id=$2`, p.ID, actor)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO content.post_votes(post_id,user_id,vote,created_at,updated_at)
 VALUES($1,$2,$3,now(),now())
 ON CONFLICT(post_id,user_id)
 DO UPDATE SET vote=EXCLUDED.vote,updated_at=now()`, p.ID, actor, vote)
	}
	if err != nil {
		return PostVoteSummary{}, err
	}
	summaries, err := queryPostVotesTx(ctx, tx, []uuid.UUID{p.ID}, actor)
	if err != nil {
		return PostVoteSummary{}, err
	}
	if err = tx.Commit(); err != nil {
		return PostVoteSummary{}, err
	}
	return summaries[p.ID], nil
}

func queryPostVotesTx(ctx context.Context, tx sqlQuerier, postIDs []uuid.UUID, actor uuid.UUID) (map[uuid.UUID]PostVoteSummary, error) {
	out := make(map[uuid.UUID]PostVoteSummary, len(postIDs))
	if len(postIDs) == 0 {
		return out, nil
	}
	rawIDs := make([]string, len(postIDs))
	for i, id := range postIDs {
		rawIDs[i] = id.String()
	}
	idsJSON, err := json.Marshal(rawIDs)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT post_id,
 COALESCE(SUM(CASE WHEN vote='like' THEN 1 ELSE 0 END),0)::int,
 COALESCE(SUM(CASE WHEN vote='dislike' THEN 1 ELSE 0 END),0)::int,
 COALESCE(MAX(CASE WHEN user_id=$2 THEN vote ELSE '' END),'')
 FROM content.post_votes
 WHERE post_id=ANY(ARRAY(SELECT (jsonb_array_elements_text($1::jsonb))::uuid)) AND vote<>'none'
 GROUP BY post_id`, string(idsJSON), actor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var postID uuid.UUID
		var summary PostVoteSummary
		if err := rows.Scan(&postID, &summary.LikeCount, &summary.DislikeCount, &summary.MyVote); err != nil {
			return nil, err
		}
		out[postID] = summary
	}
	return out, rows.Err()
}
