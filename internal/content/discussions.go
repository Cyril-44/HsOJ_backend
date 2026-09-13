package content

import (
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
)

// Discussions are tieba-style threads: the OP (楼主) opens the thread and
// everyone replies in sequential floors (跟帖).  Floors reuse the shared
// comment component; the OP itself carries the same revision semantics as a
// blog post.

type Discussion struct {
	ID                uuid.UUID       `json:"id"`
	DomainID          uuid.UUID       `json:"domainId"`
	AuthorID          uuid.UUID       `json:"authorId"`
	Title             string          `json:"title"`
	Body              string          `json:"body"`
	IsLocked          bool            `json:"isLocked"`
	IsPinned          bool            `json:"isPinned"`
	ModerationState   ModerationState `json:"moderationState"`
	CurrentRevisionID uuid.UUID       `json:"currentRevisionId"`
	RevisionNo        int             `json:"revisionNo"`
	FloorCount        int             `json:"floorCount"`
	DeletedAt         *time.Time      `json:"deletedAt,omitempty"`
	CreatedAt         time.Time       `json:"createdAt"`
	UpdatedAt         time.Time       `json:"updatedAt"`
}

type DiscussionListItem struct {
	Discussion
	AuthorDisplayName string `json:"authorDisplayName,omitempty"`
}

type DiscussionRevision struct {
	ID         uuid.UUID     `json:"id"`
	RevisionNo int           `json:"revisionNo"`
	Title      string        `json:"title"`
	Body       string        `json:"body"`
	State      RevisionState `json:"state"`
	ChangedBy  uuid.UUID     `json:"changedBy"`
	Reason     string        `json:"reason,omitempty"`
	CreatedAt  time.Time     `json:"createdAt"`
}

type storedDiscussion struct {
	Discussion
	revisions []DiscussionRevision
}

type DiscussionInput struct {
	DomainID uuid.UUID
	Title    string
	Body     string
}

type DiscussionUpdate struct {
	Title  *string
	Body   *string
	Reason string
}

type DiscussionQuery struct {
	ListQuery
	DomainID *uuid.UUID
	Pinned   *bool
}

func (s *Service) CreateDiscussion(actor uuid.UUID, input DiscussionInput) (Discussion, []DiscussionRevision, error) {
	input.Title = strings.TrimSpace(input.Title)
	if actor == uuid.Nil || !validTitle(input.Title) || !validBody(input.Body) {
		return Discussion{}, nil, ErrInvalidInput
	}
	if input.DomainID == uuid.Nil {
		input.DomainID = domain.GlobalDomainID
	}
	// Tier gate mirrors blogs: global-domain threads are personal-scope
	// (default-allow), team-domain threads need discussion.create.
	if input.DomainID == domain.GlobalDomainID {
		if !s.permissions.AllowedByDefault(actor, input.DomainID, domain.PermDiscussionCreate) {
			return Discussion{}, nil, ErrForbidden
		}
	} else if !s.permissions.Authorized(actor, input.DomainID, domain.PermDiscussionCreate) {
		return Discussion{}, nil, ErrForbidden
	}
	now := time.Now().UTC()
	revision := DiscussionRevision{
		ID: uuid.New(), RevisionNo: 1, Title: input.Title, Body: input.Body,
		State: StateActive, ChangedBy: actor, Reason: "create", CreatedAt: now,
	}
	stored := &storedDiscussion{
		Discussion: Discussion{
			ID: uuid.New(), DomainID: input.DomainID, AuthorID: actor,
			Title: input.Title, Body: input.Body, ModerationState: ModerationPublished,
			CurrentRevisionID: revision.ID, RevisionNo: 1, CreatedAt: now, UpdatedAt: now,
		},
		revisions: []DiscussionRevision{revision},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.discussions[stored.ID] = stored
	s.recordOperationLocked(EntityDiscussion, stored.ID, "", ActionCreate, actor, "create", map[string]any{
		"domainId": stored.DomainID,
	})
	return stored.Discussion, append([]DiscussionRevision(nil), stored.revisions...), nil
}

func (s *Service) Discussion(actor, discussionID uuid.UUID) (Discussion, []DiscussionRevision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, ok := s.discussions[discussionID]
	if !ok || !s.canReadDiscussionLocked(actor, stored) {
		return Discussion{}, nil, ErrNotFound
	}
	return stored.Discussion, append([]DiscussionRevision(nil), stored.revisions...), nil
}

func (s *Service) UpdateDiscussion(actor, discussionID uuid.UUID, update DiscussionUpdate) (Discussion, []DiscussionRevision, error) {
	if !optionalReason(update.Reason) {
		return Discussion{}, nil, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.discussions[discussionID]
	if !ok {
		return Discussion{}, nil, ErrNotFound
	}
	if actor != stored.AuthorID || stored.DeletedAt != nil {
		return Discussion{}, nil, ErrForbidden
	}
	next := stored.revisions[len(stored.revisions)-1]
	if update.Title != nil {
		next.Title = strings.TrimSpace(*update.Title)
	}
	if update.Body != nil {
		next.Body = *update.Body
	}
	if !validTitle(next.Title) || !validBody(next.Body) {
		return Discussion{}, nil, ErrInvalidInput
	}
	now := time.Now().UTC()
	revision := DiscussionRevision{
		ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Title: next.Title,
		Body: next.Body, State: StateActive, ChangedBy: actor,
		Reason: strings.TrimSpace(update.Reason), CreatedAt: now,
	}
	stored.revisions[len(stored.revisions)-1].State = StateSuperseded
	stored.revisions = append(stored.revisions, revision)
	stored.Title, stored.Body = revision.Title, revision.Body
	stored.CurrentRevisionID = revision.ID
	stored.RevisionNo = revision.RevisionNo
	stored.UpdatedAt = now
	s.recordOperationLocked(EntityDiscussion, stored.ID, "", ActionUpdate, actor, revision.Reason, map[string]any{
		"revisionNo": revision.RevisionNo,
	})
	return stored.Discussion, append([]DiscussionRevision(nil), stored.revisions...), nil
}

func (s *Service) DeleteDiscussion(actor, discussionID uuid.UUID, reason string) error {
	if !validReason(reason) {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.discussions[discussionID]
	if !ok {
		return ErrNotFound
	}
	if !s.canManageDiscussionLocked(actor, stored) {
		return ErrForbidden
	}
	if stored.DeletedAt != nil {
		return nil
	}
	now := time.Now().UTC()
	stored.DeletedAt = &now
	stored.UpdatedAt = now
	stored.revisions[len(stored.revisions)-1].State = StateRetracted
	s.recordOperationLocked(EntityDiscussion, stored.ID, "", ActionRetract, actor, reason, nil)
	return nil
}

func (s *Service) RestoreDiscussion(actor, discussionID uuid.UUID, reason string) (Discussion, []DiscussionRevision, error) {
	if !validReason(reason) {
		return Discussion{}, nil, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.discussions[discussionID]
	if !ok {
		return Discussion{}, nil, ErrNotFound
	}
	if !s.canManageDiscussionLocked(actor, stored) {
		return Discussion{}, nil, ErrForbidden
	}
	if stored.DeletedAt == nil {
		return stored.Discussion, append([]DiscussionRevision(nil), stored.revisions...), nil
	}
	now := time.Now().UTC()
	last := stored.revisions[len(stored.revisions)-1]
	revision := DiscussionRevision{
		ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Title: last.Title,
		Body: last.Body, State: StateActive, ChangedBy: actor,
		Reason: strings.TrimSpace(reason), CreatedAt: now,
	}
	stored.revisions = append(stored.revisions, revision)
	stored.DeletedAt = nil
	stored.CurrentRevisionID = revision.ID
	stored.RevisionNo = revision.RevisionNo
	stored.UpdatedAt = now
	s.recordOperationLocked(EntityDiscussion, stored.ID, "", ActionRestore, actor, reason, map[string]any{
		"revisionNo": revision.RevisionNo,
	})
	return stored.Discussion, append([]DiscussionRevision(nil), stored.revisions...), nil
}

func (s *Service) RestoreDiscussionRevision(actor, discussionID, revisionID uuid.UUID, reason string) (Discussion, []DiscussionRevision, error) {
	if !validReason(reason) {
		return Discussion{}, nil, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.discussions[discussionID]
	if !ok {
		return Discussion{}, nil, ErrNotFound
	}
	if actor != stored.AuthorID {
		return Discussion{}, nil, ErrForbidden
	}
	for _, historical := range stored.revisions {
		if historical.ID != revisionID {
			continue
		}
		now := time.Now().UTC()
		revision := DiscussionRevision{
			ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Title: historical.Title,
			Body: historical.Body, State: StateActive, ChangedBy: actor,
			Reason: strings.TrimSpace(reason), CreatedAt: now,
		}
		stored.revisions[len(stored.revisions)-1].State = StateSuperseded
		stored.revisions = append(stored.revisions, revision)
		stored.Title, stored.Body = revision.Title, revision.Body
		stored.CurrentRevisionID = revision.ID
		stored.RevisionNo = revision.RevisionNo
		stored.DeletedAt = nil
		stored.UpdatedAt = now
		s.recordOperationLocked(EntityDiscussion, stored.ID, "", ActionRevisionRestore, actor, reason, map[string]any{
			"fromRevisionNo": historical.RevisionNo, "toRevisionNo": revision.RevisionNo,
		})
		return stored.Discussion, append([]DiscussionRevision(nil), stored.revisions...), nil
	}
	return Discussion{}, nil, ErrNotFound
}

// SetDiscussionLock toggles the reply lock (locked threads stay readable and
// existing floors editable, but no new floors may be posted).
func (s *Service) SetDiscussionLock(actor, discussionID uuid.UUID, locked bool, reason string) (Discussion, error) {
	if !validReason(reason) {
		return Discussion{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.discussions[discussionID]
	if !ok {
		return Discussion{}, ErrNotFound
	}
	if !s.permissions.Authorized(actor, stored.DomainID, domain.PermDiscussionModerate) {
		return Discussion{}, ErrForbidden
	}
	now := time.Now().UTC()
	stored.IsLocked = locked
	stored.UpdatedAt = now
	action := ActionLock
	if !locked {
		action = ActionUnlock
	}
	s.recordOperationLocked(EntityDiscussion, stored.ID, "", action, actor, reason, nil)
	return stored.Discussion, nil
}

func (s *Service) SetDiscussionPin(actor, discussionID uuid.UUID, pinned bool, reason string) (Discussion, error) {
	if !validReason(reason) {
		return Discussion{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.discussions[discussionID]
	if !ok {
		return Discussion{}, ErrNotFound
	}
	if !s.permissions.Authorized(actor, stored.DomainID, domain.PermDiscussionModerate) {
		return Discussion{}, ErrForbidden
	}
	now := time.Now().UTC()
	stored.IsPinned = pinned
	stored.UpdatedAt = now
	action := ActionPin
	if !pinned {
		action = ActionUnpin
	}
	s.recordOperationLocked(EntityDiscussion, stored.ID, "", action, actor, reason, nil)
	return stored.Discussion, nil
}

func (s *Service) ModerateDiscussion(actor, discussionID uuid.UUID, state ModerationState, reason string) (Discussion, error) {
	if !validReason(reason) || !validModerationState(state) {
		return Discussion{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.discussions[discussionID]
	if !ok {
		return Discussion{}, ErrNotFound
	}
	if !s.permissions.Authorized(actor, stored.DomainID, domain.PermDiscussionModerate) {
		return Discussion{}, ErrForbidden
	}
	now := time.Now().UTC()
	stored.ModerationState = state
	stored.UpdatedAt = now
	s.recordOperationLocked(EntityDiscussion, stored.ID, "", ActionModerate, actor, reason, map[string]any{
		"state": state,
	})
	return stored.Discussion, nil
}

func (s *Service) ListDiscussions(actor uuid.UUID, query DiscussionQuery) (Page, error) {
	normalized, offset, err := normalizeListQuery(query.ListQuery)
	if err != nil {
		return Page{}, err
	}
	query.ListQuery = normalized
	if query.Sort != "createdAt" && query.Sort != "updatedAt" && query.Sort != "floorCount" {
		return Page{}, ErrInvalidInput
	}
	needle := strings.ToLower(query.Q)
	s.mu.RLock()
	items := make([]storedDiscussion, 0, 8)
	for _, stored := range s.discussions {
		if stored.DeletedAt != nil {
			continue
		}
		if actor != stored.AuthorID && stored.ModerationState != ModerationPublished {
			continue
		}
		if !s.canReadDiscussionLocked(actor, stored) {
			continue
		}
		if query.DomainID != nil && *query.DomainID != stored.DomainID {
			continue
		}
		if query.AuthorID != uuid.Nil && query.AuthorID != stored.AuthorID {
			continue
		}
		if query.Pinned != nil && *query.Pinned != stored.IsPinned {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(stored.Title), needle) &&
			!strings.Contains(strings.ToLower(stored.Body), needle) {
			continue
		}
		items = append(items, *stored)
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool {
		cmp := compareDiscussions(items[i], items[j], query.Sort)
		if query.Order == "desc" {
			return cmp > 0
		}
		return cmp < 0
	})
	// Pinned threads float to the top regardless of the sort key.
	sort.SliceStable(items, func(i, j int) bool { return items[i].IsPinned && !items[j].IsPinned })
	out := make([]DiscussionListItem, 0, query.Limit)
	end := offset + query.Limit
	for index := offset; index < len(items) && index < end; index++ {
		item := DiscussionListItem{Discussion: items[index].Discussion}
		item.Body = ""
		item.AuthorDisplayName = s.names.DisplayName(item.AuthorID)
		out = append(out, item)
	}
	next := ""
	if end < len(items) {
		next = encodeCursor(end)
	}
	return Page{Items: out, NextCursor: next}, nil
}

func compareDiscussions(a, b storedDiscussion, key string) int {
	switch key {
	case "updatedAt":
		if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
			return c
		}
	case "floorCount":
		if a.FloorCount != b.FloorCount {
			if a.FloorCount < b.FloorCount {
				return -1
			}
			return 1
		}
	default:
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
	}
	return strings.Compare(a.ID.String(), b.ID.String())
}

// canReadDiscussionLocked: global-domain threads are readable by every
// active non-denied user (personal tier); team threads require the
// discussion.view bit; moderators and the author see moderated threads.
func (s *Service) canReadDiscussionLocked(actor uuid.UUID, stored *storedDiscussion) bool {
	if actor == stored.AuthorID {
		return true
	}
	if stored.ModerationState != ModerationPublished {
		return s.permissions.Authorized(actor, stored.DomainID, domain.PermDiscussionModerate)
	}
	if stored.DomainID == domain.GlobalDomainID {
		return s.permissions.AllowedByDefault(actor, stored.DomainID, domain.PermDiscussionView)
	}
	return s.permissions.Authorized(actor, stored.DomainID, domain.PermDiscussionView)
}

func (s *Service) canManageDiscussionLocked(actor uuid.UUID, stored *storedDiscussion) bool {
	if actor == stored.AuthorID {
		return true
	}
	return s.permissions.Authorized(actor, stored.DomainID, domain.PermDiscussionModerate)
}

// ---------------------------------------------------------------------------
// Floors (跟帖) — the shared comment component attached to a thread.

// CreateFloor posts a new floor.  Tier gate: blog-style — global threads
// default-allow discussion.reply, team threads require the bit; locked,
// retracted or moderated-out threads accept no new floors.
func (s *Service) CreateFloor(actor, discussionID, parentID uuid.UUID, body string) (ReplyView, error) {
	s.mu.RLock()
	stored, ok := s.discussions[discussionID]
	if !ok {
		s.mu.RUnlock()
		return ReplyView{}, ErrNotFound
	}
	domainID := stored.DomainID
	authorID := stored.AuthorID
	retracted := stored.DeletedAt != nil
	locked := stored.IsLocked
	moderated := stored.ModerationState != ModerationPublished
	readable := s.canReadDiscussionLocked(actor, stored)
	s.mu.RUnlock()
	if !readable && actor != authorID {
		return ReplyView{}, ErrNotFound
	}
	if retracted || moderated {
		return ReplyView{}, ErrForbidden
	}
	if locked {
		return ReplyView{}, ErrLocked
	}
	if domainID == domain.GlobalDomainID {
		if !s.permissions.AllowedByDefault(actor, domainID, domain.PermDiscussionReply) {
			return ReplyView{}, ErrForbidden
		}
	} else if !s.permissions.Authorized(actor, domainID, domain.PermDiscussionReply) {
		return ReplyView{}, ErrForbidden
	}
	view, err := s.createReply(&s.floorStore, actor, domainID, discussionID, parentID, body)
	if err != nil {
		return ReplyView{}, err
	}
	s.mu.Lock()
	if thread, ok := s.discussions[discussionID]; ok {
		thread.FloorCount = s.floorStore.counts[discussionID]
		thread.UpdatedAt = time.Now().UTC()
	}
	s.mu.Unlock()
	return view, nil
}

func (s *Service) ListFloors(actor, discussionID uuid.UUID, query ListQuery) (Page, error) {
	s.mu.RLock()
	stored, ok := s.discussions[discussionID]
	readable := ok && s.canReadDiscussionLocked(actor, stored)
	s.mu.RUnlock()
	if !ok {
		return Page{}, ErrNotFound
	}
	if !readable {
		return Page{}, ErrForbidden
	}
	return s.listReplies(&s.floorStore, query)
}

func (s *Service) UpdateFloor(actor, floorID uuid.UUID, body, reason string) (ReplyView, error) {
	return s.updateReply(&s.floorStore, actor, floorID, body, reason)
}

func (s *Service) DeleteFloor(actor, floorID uuid.UUID, reason string) error {
	if err := s.retractReply(&s.floorStore, actor, floorID, reason); err != nil {
		return err
	}
	s.mu.Lock()
	if stored, ok := s.floorStore.items[floorID]; ok {
		if thread, ok := s.discussions[stored.targetID]; ok {
			thread.FloorCount = s.floorStore.counts[stored.targetID]
		}
	}
	s.mu.Unlock()
	return nil
}

func (s *Service) RestoreFloor(actor, floorID uuid.UUID, reason string) (ReplyView, error) {
	view, err := s.restoreReply(&s.floorStore, actor, floorID, reason)
	if err != nil {
		return ReplyView{}, err
	}
	s.mu.Lock()
	if stored, ok := s.floorStore.items[floorID]; ok {
		if thread, ok := s.discussions[stored.targetID]; ok {
			thread.FloorCount = s.floorStore.counts[stored.targetID]
		}
	}
	s.mu.Unlock()
	return view, nil
}

func (s *Service) FloorRevisions(actor, floorID uuid.UUID) ([]ReplyRevision, error) {
	return s.replyRevisions(&s.floorStore, actor, floorID)
}

func (s *Service) RestoreFloorRevision(actor, floorID, revisionID uuid.UUID, reason string) (ReplyView, error) {
	return s.restoreReplyRevision(&s.floorStore, actor, floorID, revisionID, reason)
}

// ---------------------------------------------------------------------------
// Blog comments — the same component attached to a blog.

func (s *Service) CreateComment(actor uuid.UUID, slug string, parentID uuid.UUID, body string) (ReplyView, error) {
	s.mu.RLock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		s.mu.RUnlock()
		return ReplyView{}, err
	}
	domainID, authorID := stored.DomainID, stored.AuthorID
	retracted := stored.DeletedAt != nil
	moderated := stored.ModerationState != ModerationPublished
	readable := s.canReadPostLocked(actor, stored)
	s.mu.RUnlock()
	if !readable && actor != authorID {
		return ReplyView{}, ErrNotFound
	}
	if retracted || moderated {
		return ReplyView{}, ErrForbidden
	}
	if domainID == domain.GlobalDomainID {
		if !s.permissions.AllowedByDefault(actor, domainID, domain.PermBlogComment) {
			return ReplyView{}, ErrForbidden
		}
	} else if !s.permissions.Authorized(actor, domainID, domain.PermBlogComment) {
		return ReplyView{}, ErrForbidden
	}
	view, err := s.createReply(&s.commentStore, actor, domainID, stored.ID, parentID, body)
	if err != nil {
		return ReplyView{}, err
	}
	s.mu.Lock()
	if post, ok := s.posts[stored.ID]; ok {
		post.CommentCount = s.commentStore.counts[stored.ID]
		post.UpdatedAt = time.Now().UTC()
	}
	s.mu.Unlock()
	return view, nil
}

func (s *Service) ListComments(actor uuid.UUID, slug string, query ListQuery) (Page, error) {
	s.mu.RLock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		s.mu.RUnlock()
		return Page{}, err
	}
	readable := s.canReadPostLocked(actor, stored)
	s.mu.RUnlock()
	if !readable {
		return Page{}, ErrForbidden
	}
	return s.listReplies(&s.commentStore, query)
}

func (s *Service) UpdateComment(actor, commentID uuid.UUID, body, reason string) (ReplyView, error) {
	return s.updateReply(&s.commentStore, actor, commentID, body, reason)
}

func (s *Service) DeleteComment(actor, commentID uuid.UUID, reason string) error {
	if err := s.retractReply(&s.commentStore, actor, commentID, reason); err != nil {
		return err
	}
	s.mu.Lock()
	if stored, ok := s.commentStore.items[commentID]; ok {
		if post, ok := s.posts[stored.targetID]; ok {
			post.CommentCount = s.commentStore.counts[stored.targetID]
		}
	}
	s.mu.Unlock()
	return nil
}

func (s *Service) RestoreComment(actor, commentID uuid.UUID, reason string) (ReplyView, error) {
	view, err := s.restoreReply(&s.commentStore, actor, commentID, reason)
	if err != nil {
		return ReplyView{}, err
	}
	s.mu.Lock()
	if stored, ok := s.commentStore.items[commentID]; ok {
		if post, ok := s.posts[stored.targetID]; ok {
			post.CommentCount = s.commentStore.counts[stored.targetID]
		}
	}
	s.mu.Unlock()
	return view, nil
}

func (s *Service) CommentRevisions(actor, commentID uuid.UUID) ([]ReplyRevision, error) {
	return s.replyRevisions(&s.commentStore, actor, commentID)
}

func (s *Service) RestoreCommentRevision(actor, commentID, revisionID uuid.UUID, reason string) (ReplyView, error) {
	return s.restoreReplyRevision(&s.commentStore, actor, commentID, revisionID, reason)
}
