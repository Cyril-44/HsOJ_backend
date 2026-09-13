package content

import (
	"sort"
	"time"

	"github.com/google/uuid"
)

// Operation is one immutable audit record for a content mutation — every
// create/edit/retract/restore/moderation/lock/pin/exposure change writes
// exactly one row.  Mirrors audit.events in the SQL contract; rides the
// content service snapshot for durability.
type Operation struct {
	ID         uuid.UUID      `json:"id"`
	EntityType string         `json:"entityType"` // post | comment | discussion | discussion_post
	EntityID   uuid.UUID      `json:"entityId"`
	Slug       string         `json:"slug,omitempty"` // posts carry the human handle
	Action     string         `json:"action"`         // create | update | retract | restore | revision_restore | moderate | expose | lock | unlock | pin | unpin
	ActorID    uuid.UUID      `json:"actorId"`
	Reason     string         `json:"reason,omitempty"`
	Detail     map[string]any `json:"detail,omitempty"` // e.g. {state: hidden, revisionNo: 3}
	OccurredAt time.Time      `json:"occurredAt"`
}

// Actions.
const (
	ActionCreate          = "create"
	ActionUpdate          = "update"
	ActionRetract         = "retract"
	ActionRestore         = "restore"
	ActionRevisionRestore = "revision_restore"
	ActionModerate        = "moderate"
	ActionExpose          = "expose"
	ActionLock            = "lock"
	ActionUnlock          = "unlock"
	ActionPin             = "pin"
	ActionUnpin           = "unpin"
)

// Entity types.
const (
	EntityPost           = "post"
	EntityComment        = "comment"
	EntityDiscussion     = "discussion"
	EntityDiscussionPost = "discussion_post"
)

const maxOperationsPerEntity = 1000

// recordOperationLocked appends one audit row; expects s.mu to be held.
func (s *Service) recordOperationLocked(entityType string, entityID uuid.UUID, slug, action string, actor uuid.UUID, reason string, detail map[string]any) {
	s.operations = append(s.operations, Operation{
		ID: uuid.New(), EntityType: entityType, EntityID: entityID, Slug: slug,
		Action: action, ActorID: actor, Reason: reason, Detail: detail,
		OccurredAt: time.Now().UTC(),
	})
}

// operationsFor returns the audit rows for one entity, newest last, capped
// at the most recent maxOperationsPerEntity entries; expects s.mu held.
func (s *Service) operationsForLocked(entityType string, entityID uuid.UUID) []Operation {
	out := make([]Operation, 0, 16)
	for _, op := range s.operations {
		if op.EntityType == entityType && op.EntityID == entityID {
			out = append(out, op)
		}
	}
	if len(out) > maxOperationsPerEntity {
		out = out[len(out)-maxOperationsPerEntity:]
	}
	return out
}

// trimOperationsLocked bounds the global log (oldest dropped first) so the
// snapshot document cannot grow unbounded; expects s.mu held.
func (s *Service) trimOperationsLocked() {
	const globalCap = 20000
	if len(s.operations) > globalCap {
		s.operations = s.operations[len(s.operations)-globalCap:]
	}
}

// PostOperations returns the audit trail of one blog; visibility follows
// the blog itself (authors and moderators see moderated/retracted posts).
func (s *Service) PostOperations(actor uuid.UUID, slug string) ([]Operation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return nil, err
	}
	if !s.canReadPostLocked(actor, stored) {
		return nil, ErrNotFound
	}
	return s.operationsForLocked(EntityPost, stored.ID), nil
}

// DiscussionOperations returns the audit trail of one thread.
func (s *Service) DiscussionOperations(actor, discussionID uuid.UUID) ([]Operation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, ok := s.discussions[discussionID]
	if !ok || !s.canReadDiscussionLocked(actor, stored) {
		return nil, ErrNotFound
	}
	return s.operationsForLocked(EntityDiscussion, discussionID), nil
}

// ReplyOperations returns the audit trail of one comment/floor; the author
// and domain moderators may read it (revision-history audience).
func (s *Service) ReplyOperations(store *replyStore, actor, replyID uuid.UUID) ([]Operation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, ok := store.items[replyID]
	if !ok {
		return nil, ErrNotFound
	}
	if actor != stored.AuthorID && !s.permissions.Authorized(actor, stored.domainID, store.moderatePermission) {
		return nil, ErrForbidden
	}
	return s.operationsForLocked(store.entityType, replyID), nil
}

// CommentOperations / FloorOperations are the typed wrappers.
func (s *Service) CommentOperations(actor, commentID uuid.UUID) ([]Operation, error) {
	return s.ReplyOperations(&s.commentStore, actor, commentID)
}

func (s *Service) FloorOperations(actor, floorID uuid.UUID) ([]Operation, error) {
	return s.ReplyOperations(&s.floorStore, actor, floorID)
}

// AllOperations exposes the global trail (admin surfaces).
func (s *Service) AllOperations() []Operation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Operation, len(s.operations))
	copy(out, s.operations)
	sort.SliceStable(out, func(i, j int) bool { return out[i].OccurredAt.Before(out[j].OccurredAt) })
	return out
}
