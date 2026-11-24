package content

import (
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

// The comment component is shared verbatim by blog comments and discussion
// floors: both are markdown replies with a sequential floor number, an
// optional parent floor (贴吧“回复某楼”), immutable revision history and the
// same search/sort list contract.

type Reply struct {
	ID         uuid.UUID     `json:"id"`
	ParentID   uuid.UUID     `json:"parentId,omitempty"`
	Floor      int           `json:"floor"`
	AuthorID   uuid.UUID     `json:"authorId"`
	Body       string        `json:"body"`
	RevisionNo int           `json:"revisionNo"`
	State      RevisionState `json:"state"`
	CreatedAt  time.Time     `json:"createdAt"`
	UpdatedAt  time.Time     `json:"updatedAt"`
	DeletedAt  *time.Time    `json:"deletedAt,omitempty"`
}

type ReplyView struct {
	Reply
	AuthorDisplayName string            `json:"authorDisplayName,omitempty"`
	AuthorRole        string            `json:"authorRole,omitempty"`
	AuthorTags        []string          `json:"authorTags,omitempty"`
	Reactions         []ReactionSummary `json:"reactions"`
	ChildCount        int               `json:"childCount"`
	Parent            *ReplyParentView  `json:"parent,omitempty"`
}

// ReplyParentView contains only the parent floor metadata needed to jump to it.
type ReplyParentView struct {
	ID                uuid.UUID `json:"id"`
	Floor             int       `json:"floor"`
	AuthorID          uuid.UUID `json:"authorId"`
	AuthorDisplayName string    `json:"authorDisplayName,omitempty"`
}

type ReplyRevision struct {
	ID         uuid.UUID     `json:"id"`
	RevisionNo int           `json:"revisionNo"`
	Body       string        `json:"body"`
	State      RevisionState `json:"state"`
	ChangedBy  uuid.UUID     `json:"changedBy"`
	Reason     string        `json:"reason,omitempty"`
	CreatedAt  time.Time     `json:"createdAt"`
}

type storedReply struct {
	Reply
	teamID    uuid.UUID // owning domain, cached from the parent resource
	targetID  uuid.UUID // owning blog/discussion
	revisions []ReplyRevision
}

// replyStore holds one comment universe (blog comments or discussion
// floors).  Floors are assigned atomically per target; moderatePermission is
// the domain bit that lets moderators police this universe.
type replyStore struct {
	entityType string // comment | discussion_post (audit trail key)
	items      map[uuid.UUID]*storedReply
	order      map[uuid.UUID][]uuid.UUID
	nextFloor  map[uuid.UUID]int
	counts     map[uuid.UUID]int // active replies per target
	reactions  map[uuid.UUID]map[string]map[uuid.UUID]time.Time

	moderatePermission teamModel.Permission
}

func newReplyStore(moderatePermission teamModel.Permission, entityType string) replyStore {
	return replyStore{
		entityType:         entityType,
		items:              map[uuid.UUID]*storedReply{},
		order:              map[uuid.UUID][]uuid.UUID{},
		nextFloor:          map[uuid.UUID]int{},
		counts:             map[uuid.UUID]int{},
		reactions:          map[uuid.UUID]map[string]map[uuid.UUID]time.Time{},
		moderatePermission: moderatePermission,
	}
}

func (s *Service) createReply(store *replyStore, actor, teamID, targetID, parentID uuid.UUID, body string) (ReplyView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createReplyLocked(store, actor, teamID, targetID, parentID, body)
}

// createReplyLocked appends a reply while the caller holds s.mu. Keeping this
// primitive separate lets blog lock checks and comment creation serialize in
// the in-memory service just as they do in the SQL write unit.
func (s *Service) createReplyLocked(store *replyStore, actor, teamID, targetID, parentID uuid.UUID, body string) (ReplyView, error) {
	if !validBody(body) {
		return ReplyView{}, ErrInvalidInput
	}
	if parentID != uuid.Nil {
		parent, ok := store.items[parentID]
		if !ok || parent.TargetOf() != targetID || parent.State != StateActive {
			return ReplyView{}, ErrInvalidInput
		}
	}
	store.nextFloor[targetID]++
	floor := store.nextFloor[targetID]
	now := time.Now().UTC()
	revision := ReplyRevision{
		ID: uuid.New(), RevisionNo: 1, Body: body, State: StateActive,
		ChangedBy: actor, Reason: "create", CreatedAt: now,
	}
	stored := &storedReply{
		Reply: Reply{
			ID: uuid.New(), ParentID: parentID, Floor: floor, AuthorID: actor,
			Body: body, RevisionNo: 1, State: StateActive, CreatedAt: now, UpdatedAt: now,
		},
		teamID:    teamID,
		targetID:  targetID,
		revisions: []ReplyRevision{revision},
	}
	store.items[stored.ID] = stored
	store.order[targetID] = append(store.order[targetID], stored.ID)
	store.counts[targetID]++
	detail := map[string]any{"floor": stored.Floor}
	if teamID != uuid.Nil {
		detail["teamId"] = teamID
	}
	s.recordOperationLocked(store.entityType, stored.ID, "", ActionCreate, actor, "create", detail)
	return stored.view(s.names), nil
}

func (s *Service) updateReply(store *replyStore, actor, replyID uuid.UUID, body, reason string) (ReplyView, error) {
	if !validBody(body) || !optionalReason(reason) {
		return ReplyView{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := store.items[replyID]
	if !ok {
		return ReplyView{}, ErrNotFound
	}
	if actor != stored.AuthorID || stored.DeletedAt != nil {
		return ReplyView{}, ErrForbidden
	}
	if stored.State == StateActive && stored.Body == body {
		return s.decorateReplyLocked(store, actor, stored.view(s.names)), nil
	}
	now := time.Now().UTC()
	revision := ReplyRevision{
		ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Body: body, State: StateActive,
		ChangedBy: actor, Reason: strings.TrimSpace(reason), CreatedAt: now,
	}
	stored.revisions[len(stored.revisions)-1].State = StateSuperseded
	stored.revisions = append(stored.revisions, revision)
	stored.Body = body
	stored.RevisionNo = revision.RevisionNo
	stored.UpdatedAt = now
	s.recordOperationLocked(store.entityType, replyID, "", ActionUpdate, actor, reason, map[string]any{
		"revisionNo": revision.RevisionNo,
	})
	return s.decorateReplyLocked(store, actor, stored.view(s.names)), nil
}

// retractReply hides a reply (logical delete).  The author may retract their
// own; domain moderators may retract any.  Privileged write: reason required.
func (s *Service) retractReply(store *replyStore, actor, replyID uuid.UUID, reason string) error {
	if !validReason(reason) {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := store.items[replyID]
	if !ok {
		return ErrNotFound
	}
	if actor != stored.AuthorID && !s.permissions.Authorized(actor, stored.teamID, store.moderatePermission) {
		return ErrForbidden
	}
	if stored.DeletedAt != nil {
		return nil
	}
	now := time.Now().UTC()
	stored.DeletedAt = &now
	stored.State = StateRetracted
	stored.UpdatedAt = now
	store.counts[stored.TargetOf()]--
	s.recordOperationLocked(store.entityType, replyID, "", ActionRetract, actor, reason, nil)
	return nil
}

func (s *Service) restoreReply(store *replyStore, actor, replyID uuid.UUID, reason string) (ReplyView, error) {
	if !validReason(reason) {
		return ReplyView{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := store.items[replyID]
	if !ok {
		return ReplyView{}, ErrNotFound
	}
	if actor != stored.AuthorID && !s.permissions.Authorized(actor, stored.teamID, store.moderatePermission) {
		return ReplyView{}, ErrForbidden
	}
	if stored.DeletedAt == nil {
		return s.decorateReplyLocked(store, actor, stored.view(s.names)), nil
	}
	now := time.Now().UTC()
	stored.DeletedAt = nil
	stored.State = StateActive
	stored.UpdatedAt = now
	store.counts[stored.TargetOf()]++
	s.recordOperationLocked(store.entityType, replyID, "", ActionRestore, actor, reason, nil)
	return s.decorateReplyLocked(store, actor, stored.view(s.names)), nil
}

func (s *Service) replyRevisions(store *replyStore, actor, replyID uuid.UUID) ([]ReplyRevision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, ok := store.items[replyID]
	if !ok {
		return nil, ErrNotFound
	}
	if !s.canViewReplyLocked(store, actor, stored) {
		return nil, ErrForbidden
	}
	return append([]ReplyRevision(nil), stored.revisions...), nil
}

func (s *Service) canViewReplyLocked(store *replyStore, actor uuid.UUID, stored *storedReply) bool {
	if store == &s.commentStore {
		post := s.posts[stored.targetID]
		return post != nil && s.canReadPostLocked(actor, post)
	}
	thread := s.discussions[stored.targetID]
	return thread != nil && s.canReadDiscussionLocked(actor, thread)
}

// restoreReplyRevision creates a new active revision copied from a
// historical one; history itself is never rewritten.
func (s *Service) restoreReplyRevision(store *replyStore, actor, replyID, revisionID uuid.UUID, reason string) (ReplyView, error) {
	if !validReason(reason) {
		return ReplyView{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := store.items[replyID]
	if !ok {
		return ReplyView{}, ErrNotFound
	}
	if actor != stored.AuthorID && !s.permissions.Authorized(actor, stored.teamID, store.moderatePermission) {
		return ReplyView{}, ErrForbidden
	}
	for _, historical := range stored.revisions {
		if historical.ID != revisionID {
			continue
		}
		if stored.State == StateActive && stored.Body == historical.Body {
			return s.decorateReplyLocked(store, actor, stored.view(s.names)), nil
		}
		now := time.Now().UTC()
		revision := ReplyRevision{
			ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Body: historical.Body,
			State: StateActive, ChangedBy: actor, Reason: strings.TrimSpace(reason), CreatedAt: now,
		}
		stored.revisions[len(stored.revisions)-1].State = StateSuperseded
		stored.revisions = append(stored.revisions, revision)
		stored.Body = historical.Body
		stored.RevisionNo = revision.RevisionNo
		stored.State = StateActive
		stored.DeletedAt = nil
		stored.UpdatedAt = now
		s.recordOperationLocked(store.entityType, replyID, "", ActionRevisionRestore, actor, reason, map[string]any{
			"fromRevisionNo": historical.RevisionNo, "toRevisionNo": revision.RevisionNo,
		})
		return s.decorateReplyLocked(store, actor, stored.view(s.names)), nil
	}
	return ReplyView{}, ErrNotFound
}

// listReplies is the shared search/sort endpoint core.  canView is decided
// by the caller (blog visibility or discussion readability); the floor store
// additionally accepts any active reader of the thread.
func (s *Service) listReplies(store *replyStore, actor uuid.UUID, query ListQuery) (Page, error) {
	if query.Page == 0 && query.PageSize == 0 && query.Cursor == "" {
		query.Page = 1
		query.PageSize = defaultPageSize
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
	needle := strings.ToLower(query.Q)
	s.mu.RLock()
	views := make([]ReplyView, 0, 8)
	for _, stored := range store.items {
		if stored.State != StateActive {
			continue
		}
		if query.AuthorID != uuid.Nil && stored.AuthorID != query.AuthorID {
			continue
		}
		// Flat 贴吧 view by default: every floor appears in sequence; a
		// parent filter narrows the listing to one branch (回复某楼).
		if query.ParentID != nil && *query.ParentID != stored.ParentID {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(stored.Body), needle) {
			continue
		}
		views = append(views, stored.view(s.names))
	}
	s.mu.RUnlock()
	for i := range views {
		views[i] = s.decorateReply(store, actor, views[i])
	}
	sort.Slice(views, func(i, j int) bool {
		cmp := compareReplies(views[i], views[j], query.Sort)
		if query.Order == "desc" {
			return cmp > 0
		}
		return cmp < 0
	})
	offset = min(offset, len(views))
	end := offset + min(query.Limit, len(views)-offset)
	if end > len(views) {
		end = len(views)
	}
	next := ""
	if end < len(views) {
		next = encodeCursor(end)
	}
	return Page{Items: views[offset:end], NextCursor: next, Total: len(views), Page: query.Page, PageSize: query.PageSize}, nil
}

func ptrUUID(id uuid.UUID) *uuid.UUID { return &id }

func (s *Service) decorateReply(store *replyStore, actor uuid.UUID, view ReplyView) ReplyView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.decorateReplyLocked(store, actor, view)
}

func (s *Service) decorateReplyLocked(store *replyStore, actor uuid.UUID, view ReplyView) ReplyView {
	for _, child := range store.items {
		if child.ParentID == view.ID && child.State == StateActive {
			view.ChildCount++
		}
	}
	if parent, ok := store.items[view.ParentID]; ok && parent.State == StateActive {
		view.Parent = &ReplyParentView{ID: parent.ID, Floor: parent.Floor, AuthorID: parent.AuthorID, AuthorDisplayName: s.names.DisplayName(parent.AuthorID)}
	}
	view.Reactions = store.reactionsForLocked(view.ID, actor)
	return view
}

func compareReplies(a, b ReplyView, key string) int {
	switch key {
	case "floor":
		if a.Floor != b.Floor {
			if a.Floor < b.Floor {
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

func (stored *storedReply) view(names Names) ReplyView {
	displayName, role, tags := applyAuthorMeta(names, stored.AuthorID)
	view := ReplyView{
		Reply:             stored.Reply,
		AuthorDisplayName: displayName,
		AuthorRole:        role,
		AuthorTags:        tags,
		Reactions:         []ReactionSummary{},
	}
	if stored.ParentID == uuid.Nil {
		view.ParentID = uuid.Nil
	}
	return view
}

// TargetOf returns the owning blog/discussion of a reply.
func (stored *storedReply) TargetOf() uuid.UUID { return stored.targetID }
