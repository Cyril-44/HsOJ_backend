package audit

import (
	"database/sql"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Site-wide audit log: one immutable row per security-relevant mutation
// (account security changes, permission/role changes, admin operations,
// problem lifecycle).  The admin console filters these by source with
// random-access pages.  Committed to PostgreSQL before returning.

// Sources.  The log viewer offers one checkbox per source.
const (
	SourceUser        = "user"        // 账号安全资料（密码/邮箱）
	SourceAuth        = "auth"        // 登录与访问令牌签发
	SourcePermissions = "permissions" // 用户权限覆盖（allow/deny/clear）
	SourceAdmin       = "admin"       // 后台用户管理（角色/封禁）
	SourceProblem     = "problem"     // 题目生命周期（元数据/删除/恢复/公开/授权）
)

const (
	SourceTeam     = "team"
	SourceBlog     = "blog"
	SourceContest  = "contest"
	SourcePastebin = "pastebin"
)

var Sources = []string{SourceUser, SourcePermissions, SourceAdmin, SourceProblem, SourceTeam, SourceBlog, SourceContest, SourcePastebin, SourceAuth}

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
	db     *sql.DB
	mu     sync.Mutex
	events []Event
}

func New() *Service {
	return &Service{events: make([]Event, 0, 256)}
}

// Record appends one audit row (newest first is NOT maintained here; Query
// sorts). History is never truncated.
func (s *Service) Record(source, action string, actor uuid.UUID, targetType, targetID, summary, reason string, detail map[string]any) {
	if s.db != nil {
		s.insert(source, action, actor, targetType, targetID, summary, reason, detail)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, Event{
		ID: uuid.New(), Source: source, Action: action, ActorID: actor,
		TargetType: targetType, TargetID: targetID, Summary: summary,
		Reason: reason, Detail: detail, OccurredAt: time.Now().UTC(),
	})
}

// Query returns one page (1-based, newest first) plus the total, filtered to
// the requested sources (empty = all sources).
func (s *Service) Query(sources []string, page, pageSize int) ([]Event, int) {
	return s.QueryFiltered(Filter{Sources: sources}, page, pageSize)
}

func (s *Service) QueryFiltered(filter Filter, page, pageSize int) ([]Event, int) {
	if s.db != nil {
		return s.querySQL(filter, page, pageSize)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	filtered := make([]Event, 0, len(s.events))
	for i := len(s.events) - 1; i >= 0; i-- { // newest first
		event := s.events[i]
		if !filter.Matches(event.Source, event.Action, event.ActorID.String(), event.OccurredAt) {
			continue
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

// ActionOptions is independent of the current page and filters, including
// historical action codes no longer emitted by the current application.
func (s *Service) ActionOptions() []ActionOption {
	if s.db != nil {
		return s.actionOptionsSQL()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[ActionOption]bool{}
	out := []ActionOption{}
	for _, e := range s.events {
		o := ActionOption{e.Source, e.Action}
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Action < out[j].Action
	})
	return out
}
