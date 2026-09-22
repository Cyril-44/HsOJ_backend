package content

import "github.com/google/uuid"

// Snapshot/restore adapters for the content service (blogs + comments,
// discussions + floors, with their immutable revision chains).

type postState struct {
	Post      Post           `json:"post"`
	Revisions []PostRevision `json:"revisions"`
}

type commentState struct {
	Reply     Reply           `json:"reply"`
	DomainID  uuid.UUID       `json:"domainId"`
	TargetID  uuid.UUID       `json:"targetId"`
	Revisions []ReplyRevision `json:"revisions"`
}

type discussionState struct {
	Discussion Discussion           `json:"discussion"`
	Revisions  []DiscussionRevision `json:"revisions"`
}

type contentSnapshot struct {
	Posts       []postState         `json:"posts"`
	Comments    []commentState      `json:"blogComments"`
	Order       map[string][]string `json:"commentOrder"`
	Counts      map[string]int      `json:"commentCounts"`
	Discussions []discussionState   `json:"discussions"`
	Floors      []commentState      `json:"floors"`
	FloorOrder  map[string][]string `json:"floorOrder"`
	FloorCounts map[string]int      `json:"floorCounts"`
	Operations  []Operation         `json:"operations"`
}

// TakeDirtyDoc returns the whole-service document when anything changed
// since the last swap.
func (s *Service) TakeDirtyDoc() (any, bool) {
	if !s.mu.SwapDirty() {
		return nil, false
	}
	return s.ExportState(), true
}

func (s *Service) ExportState() any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snapshot := contentSnapshot{
		Order: map[string][]string{}, Counts: map[string]int{},
		FloorOrder: map[string][]string{}, FloorCounts: map[string]int{},
	}
	for _, stored := range s.posts {
		snapshot.Posts = append(snapshot.Posts, postState{
			Post: stored.Post, Revisions: append([]PostRevision(nil), stored.revisions...),
		})
	}
	exportReplies := func(store replyStore) []commentState {
		out := make([]commentState, 0, len(store.items))
		for _, reply := range store.items {
			out = append(out, commentState{
				Reply: reply.Reply, DomainID: reply.domainID, TargetID: reply.targetID,
				Revisions: append([]ReplyRevision(nil), reply.revisions...),
			})
		}
		return out
	}
	snapshot.Comments = exportReplies(s.commentStore)
	for targetID, order := range s.commentStore.order {
		list := make([]string, 0, len(order))
		for _, id := range order {
			list = append(list, id.String())
		}
		snapshot.Order[targetID.String()] = list
	}
	for targetID, count := range s.commentStore.counts {
		snapshot.Counts[targetID.String()] = count
	}
	for _, stored := range s.discussions {
		snapshot.Discussions = append(snapshot.Discussions, discussionState{
			Discussion: stored.Discussion,
			Revisions:  append([]DiscussionRevision(nil), stored.revisions...),
		})
	}
	snapshot.Floors = exportReplies(s.floorStore)
	for targetID, order := range s.floorStore.order {
		list := make([]string, 0, len(order))
		for _, id := range order {
			list = append(list, id.String())
		}
		snapshot.FloorOrder[targetID.String()] = list
	}
	for targetID, count := range s.floorStore.counts {
		snapshot.FloorCounts[targetID.String()] = count
	}
	snapshot.Operations = append([]Operation(nil), s.operations...)
	return snapshot
}

func (s *Service) ImportState(payload any) error {
	raw, ok := payload.(*contentSnapshot)
	if !ok {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.posts = map[uuid.UUID]*storedPost{}
	s.postBySlug = map[string]uuid.UUID{}
	for _, state := range raw.Posts {
		stored := &storedPost{Post: state.Post, revisions: state.Revisions}
		s.posts[stored.ID] = stored
		s.postBySlug[stored.Slug] = stored.ID
	}
	importReplies := func(store *replyStore, states []commentState, order map[string][]string, counts map[string]int) {
		store.items = map[uuid.UUID]*storedReply{}
		store.order = map[uuid.UUID][]uuid.UUID{}
		store.nextFloor = map[uuid.UUID]int{}
		store.counts = map[uuid.UUID]int{}
		maxFloor := map[uuid.UUID]int{}
		for _, state := range states {
			reply := &storedReply{
				Reply: state.Reply, domainID: state.DomainID, targetID: state.TargetID,
				revisions: state.Revisions,
			}
			store.items[reply.ID] = reply
			if reply.Floor > maxFloor[reply.targetID] {
				maxFloor[reply.targetID] = reply.Floor
			}
		}
		for targetID, list := range order {
			parsed, err := uuid.Parse(targetID)
			if err != nil {
				continue
			}
			for _, id := range list {
				if replyID, err := uuid.Parse(id); err == nil {
					store.order[parsed] = append(store.order[parsed], replyID)
				}
			}
		}
		for targetID, count := range counts {
			if parsed, err := uuid.Parse(targetID); err == nil {
				store.counts[parsed] = count
			}
		}
		store.nextFloor = maxFloor
	}
	importReplies(&s.commentStore, raw.Comments, raw.Order, raw.Counts)
	importReplies(&s.floorStore, raw.Floors, raw.FloorOrder, raw.FloorCounts)
	s.discussions = map[uuid.UUID]*storedDiscussion{}
	for _, state := range raw.Discussions {
		stored := &storedDiscussion{Discussion: state.Discussion, revisions: state.Revisions}
		s.discussions[stored.ID] = stored
	}
	s.operations = append([]Operation(nil), raw.Operations...)
	return nil
}
