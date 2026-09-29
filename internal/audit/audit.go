package audit

import (
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Site-wide audit log: one immutable row per security-relevant mutation
// (account security changes, permission/role changes, admin operations,
// problem lifecycle).  The admin console filters these by source with
// random-access pages.  Rides the document checkpoint for durability.

// Sources.  The log viewer offers one checkbox per source.
const (
	SourceUser        = "user"        // 账号安全资料（密码/邮箱）
	SourcePermissions = "permissions" // 用户权限覆盖（allow/deny/clear）
	SourceAdmin       = "admin"       // 后台用户管理（角色/封禁）
	SourceProblem     = "problem"     // 题目生命周期（元数据/删除/恢复/公开/授权）
)

var Sources = []string{SourceUser, SourcePermissions, SourceAdmin, SourceProblem}

const maxEvents = 20000

// Event is one audit row; Summary carries a short human-readable zh line.
type Event struct {
	ID         uuid.UUID      `json:"id"`
	Source     string         `json:"source"`
	Action     string         `json:"action"`
	ActorID    uuid.UUID      `json:"actorId"`
	TargetType string         `json:"targetType,omitempty"` // user | problem | domain
	TargetID   string         `json:"targetId,omitempty"`   // uuid 或 slug
	Summary    string         `json:"summary"`
	Reason     string         `json:"reason,omitempty"`
	Detail     map[string]any `json:"detail,omitempty"`
	OccurredAt time.Time      `json:"occurredAt"`
}

type Service struct {
	mu     sync.Mutex
	events []Event
	dirty  bool
}

func New() *Service {
	return &Service{events: make([]Event, 0, 256)}
}

// Record appends one audit row (newest first is NOT maintained here; Query
// sorts).  Older rows are dropped past the cap.
func (s *Service) Record(source, action string, actor uuid.UUID, targetType, targetID, summary, reason string, detail map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, Event{
		ID: uuid.New(), Source: source, Action: action, ActorID: actor,
		TargetType: targetType, TargetID: targetID, Summary: summary,
		Reason: reason, Detail: detail, OccurredAt: time.Now().UTC(),
	})
	if len(s.events) > maxEvents {
		s.events = s.events[len(s.events)-maxEvents:]
	}
	s.dirty = true
}

// Query returns one page (1-based, newest first) plus the total, filtered to
// the requested sources (empty = all sources).
func (s *Service) Query(sources []string, page, pageSize int) ([]Event, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[string]struct{}{}
	for _, source := range sources {
		if source = strings.TrimSpace(source); source != "" {
			want[strings.ToLower(source)] = struct{}{}
		}
	}
	filtered := make([]Event, 0, len(s.events))
	for i := len(s.events) - 1; i >= 0; i-- { // newest first
		event := s.events[i]
		if len(want) > 0 {
			if _, ok := want[event.Source]; !ok {
				continue
			}
		}
		filtered = append(filtered, event)
	}
	total := len(filtered)
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}
	start := (page - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	return filtered[start:end], total
}

// ---- document checkpoint (SaveState/LoadState wiring in the API server) ----

type stateDoc struct {
	Events []Event `json:"events"`
}

func (s *Service) ExportState() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return stateDoc{Events: append([]Event(nil), s.events...)}
}

func (s *Service) ImportState(doc any) error {
	parsed, ok := doc.(map[string]any)
	if !ok {
		return nil // legacy/empty document: keep the fresh state
	}
	// Round-trip through the JSON-shaped document the checkpoint stores.
	events := make([]Event, 0, len(parsed["events"].([]any)))
	for _, raw := range parsed["events"].([]any) {
		if row, ok := raw.(map[string]any); ok {
			event := Event{
				Summary: str(row["summary"]), Reason: str(row["reason"]),
				Source: str(row["source"]), Action: str(row["action"]),
				TargetType: str(row["targetType"]), TargetID: str(row["targetID"]),
			}
			if id, err := uuid.Parse(str(row["id"])); err == nil {
				event.ID = id
			}
			if actor, err := uuid.Parse(str(row["actorId"])); err == nil {
				event.ActorID = actor
			}
			if at, err := time.Parse(time.RFC3339Nano, str(row["occurredAt"])); err == nil {
				event.OccurredAt = at
			}
			events = append(events, event)
		}
	}
	s.mu.Lock()
	s.events = events
	s.mu.Unlock()
	return nil
}

func str(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func (s *Service) TakeDirtyDoc() (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil, false
	}
	s.dirty = false
	return s.ExportState(), true
}
