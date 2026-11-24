// Package content implements blogs (content.posts) and their tieba-style
// comment component, plus discussion threads (community.discussions) whose
// floor posts reuse the same comment core.  Permission tiers mirror the
// domain model: global-domain personal actions default-allow for active
// users, team-domain actions require the domain role bitmap, private
// resources stay author-only, and moderation requires the domain moderator
// bit.  Persistence counterpart: content.* and community.* in db/schema.sql.
package content

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

var (
	ErrInvalidInput         = errors.New("invalid content input")
	ErrNotFound             = errors.New("content resource not found")
	ErrForbidden            = errors.New("permission denied")
	ErrSlugExists           = errors.New("slug already exists")
	ErrLocked               = errors.New("discussion is locked")
	ErrCommentsLocked       = errors.New("blog comments are locked")
	errNoPostSettingsChange = errors.New("no blog settings changed")
)

// Permissions is the domain evaluation surface; *domain.Service satisfies it.
type Permissions interface {
	Authorized(actor, teamID uuid.UUID, permission teamModel.Permission) bool
	AllowedByDefault(actor, teamID uuid.UUID, permission teamModel.Permission) bool
	IsPlatformAdmin(actor uuid.UUID) bool
}

// Names resolves display names for list rendering; *auth.Service satisfies it.
type Names interface {
	DisplayName(id uuid.UUID) string
}

// UserBadgeProvider optionally resolves role and custom tags alongside the
// display name; *auth.Service satisfies it while plain test fakes remain valid.
type UserBadgeProvider interface {
	UserBadges(id uuid.UUID) (displayName, role string, tags []string)
}

func (s *Service) authorMeta(id uuid.UUID) (string, string, []string) {
	if s.names == nil {
		return "", "", nil
	}
	if provider, ok := s.names.(UserBadgeProvider); ok {
		return provider.UserBadges(id)
	}
	return s.names.DisplayName(id), "", nil
}

func applyAuthorMeta(names Names, id uuid.UUID) (string, string, []string) {
	if names == nil {
		return "", "", nil
	}
	if provider, ok := names.(UserBadgeProvider); ok {
		return provider.UserBadges(id)
	}
	return names.DisplayName(id), "", nil
}

type Visibility string

const (
	VisibilityPublic  Visibility = "public"  // visible site-wide
	VisibilityTeam    Visibility = "team"    // visible inside the owning team
	VisibilityPrivate Visibility = "private" // author only
)

type ModerationState string

const (
	ModerationPublished ModerationState = "published"
	ModerationHidden    ModerationState = "hidden"
	ModerationRemoved   ModerationState = "removed"
)

// RevisionState mirrors audit.revision_state.
type RevisionState string

const (
	StateActive     RevisionState = "active"
	StateSuperseded RevisionState = "superseded"
	StateRetracted  RevisionState = "retracted"
)

const (
	maxTitleLength   = 200
	maxBodyLength    = 65536
	defaultPageSize  = 20
	maxPageSize      = 100
	globalDomainHint = "global"
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,127}$`)

// ---------------------------------------------------------------------------
// Shared list plumbing (opaque cursors, sort orders)

// ListQuery is the shared search/sort contract for blogs, comments and
// discussion floors.  Q performs a case-insensitive substring match over
// markdown bodies (and titles for blogs).
type ListQuery struct {
	Page     int
	PageSize int
	Q        string
	AuthorID uuid.UUID
	ParentID *uuid.UUID
	Sort     string // floor | createdAt | updatedAt | title
	Order    string // asc | desc (desc default)
	Limit    int
	Cursor   string
	View     string // linear | tree
}

type Page struct {
	Total      int    `json:"total"`
	Page       int    `json:"page,omitempty"`
	PageSize   int    `json:"pageSize,omitempty"`
	Items      any    `json:"items"`
	NextCursor string `json:"nextCursor"`
}

func parseCursor(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	decoded, err := base64.URLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return 0, ErrInvalidInput
	}
	offset, err := strconv.Atoi(strings.TrimPrefix(string(decoded), "o:"))
	if err != nil || offset < 0 {
		return 0, ErrInvalidInput
	}
	return offset, nil
}

func encodeCursor(offset int) string {
	if offset < 0 {
		return ""
	}
	return base64.URLEncoding.EncodeToString([]byte(fmt.Sprintf("o:%d", offset)))
}

func normalizeListQuery(query ListQuery) (ListQuery, int, error) {
	query.Q = strings.TrimSpace(query.Q)
	if len(query.Q) > 256 {
		return query, 0, ErrInvalidInput
	}
	if query.Sort == "" {
		query.Sort = "createdAt"
	}
	if query.Order == "" {
		query.Order = "desc"
	}
	if query.Order != "asc" && query.Order != "desc" {
		return query, 0, ErrInvalidInput
	}
	offset, err := parseCursor(query.Cursor)
	if err != nil {
		return query, 0, err
	}
	if query.Limit <= 0 {
		query.Limit = defaultPageSize
	}
	if query.Limit > maxPageSize {
		query.Limit = maxPageSize
	}
	if query.PageSize > 0 {
		query.Page = max(1, query.Page)
		query.PageSize = min(query.PageSize, maxPageSize)
		query.Limit = query.PageSize
		offset = int(^uint(0) >> 1)
		if query.Page-1 <= offset/query.Limit {
			offset = (query.Page - 1) * query.Limit
		}
	}
	return query, offset, nil
}

func validTitle(title string) bool {
	title = strings.TrimSpace(title)
	return title != "" && len(title) <= maxTitleLength
}

func validBody(body string) bool {
	body = strings.TrimSpace(body)
	return body != "" && len(body) <= maxBodyLength
}

func validVisibility(v Visibility) bool {
	return v == VisibilityPublic || v == VisibilityTeam || v == VisibilityPrivate
}

func validModerationState(state ModerationState) bool {
	return state == ModerationPublished || state == ModerationHidden || state == ModerationRemoved
}

func validReason(reason string) bool {
	reason = strings.TrimSpace(reason)
	return reason != "" && len(reason) <= 2048
}

func optionalReason(reason string) bool { return len(strings.TrimSpace(reason)) <= 2048 }

// ---------------------------------------------------------------------------
// Blogs

type Post struct {
	ID                uuid.UUID       `json:"id"`
	TeamID            uuid.UUID       `json:"teamId,omitzero"`
	AuthorID          uuid.UUID       `json:"authorId"`
	AuthorDisplayName string          `json:"authorDisplayName,omitempty"`
	AuthorRole        string          `json:"authorRole,omitempty"`
	AuthorTags        []string        `json:"authorTags,omitempty"`
	Slug              string          `json:"slug"`
	Title             string          `json:"title"`
	Body              string          `json:"body"`
	Visibility        Visibility      `json:"visibility"`
	ModerationState   ModerationState `json:"moderationState"`
	IsGloballyExposed bool            `json:"isGloballyExposed"`
	IsPinned          bool            `json:"isPinned"`
	CommentsLocked    bool            `json:"commentsLocked"`
	CurrentRevisionID uuid.UUID       `json:"currentRevisionId"`
	RevisionNo        int             `json:"revisionNo"`
	CommentCount      int             `json:"commentCount"`
	LikeCount         int             `json:"likeCount"`
	DislikeCount      int             `json:"dislikeCount"`
	MyVote            string          `json:"myVote,omitempty"`
	DeletedAt         *time.Time      `json:"deletedAt,omitempty"`
	CreatedAt         time.Time       `json:"createdAt"`
	UpdatedAt         time.Time       `json:"updatedAt"`
}

func (p Post) withHydratedMeta(names Names, votes PostVoteSummary) Post {
	p.AuthorDisplayName, p.AuthorRole, p.AuthorTags = applyAuthorMeta(names, p.AuthorID)
	p.LikeCount = votes.LikeCount
	p.DislikeCount = votes.DislikeCount
	p.MyVote = votes.MyVote
	return p
}

func (p Post) persisted() Post {
	p.AuthorDisplayName = ""
	p.AuthorRole = ""
	p.AuthorTags = nil
	p.LikeCount = 0
	p.DislikeCount = 0
	p.MyVote = ""
	return p
}

type PostSummary struct {
	Post
	Body string `json:"-"`
}

type PostRevision struct {
	ID         uuid.UUID     `json:"id"`
	RevisionNo int           `json:"revisionNo"`
	Title      string        `json:"title"`
	Body       string        `json:"body"`
	State      RevisionState `json:"state"`
	ChangedBy  uuid.UUID     `json:"changedBy"`
	Reason     string        `json:"reason,omitempty"`
	CreatedAt  time.Time     `json:"createdAt"`
}

type storedPost struct {
	Post
	revisions []PostRevision
}

type PostInput struct {
	TeamID     uuid.UUID
	Slug       string
	Title      string
	Body       string
	Visibility Visibility
}

// Service queries SQL for each operation and uses temporary aggregates for
// validation. No business objects are retained between production requests.
type Service struct {
	db            *sql.DB
	transaction   *sql.Tx
	operationSink func(Operation)
	mu            sync.RWMutex
	permissions   Permissions
	names         Names
	operations    []Operation

	posts      map[uuid.UUID]*storedPost
	postBySlug map[string]uuid.UUID
	postVotes  map[uuid.UUID]map[uuid.UUID]string

	// replyStore is the reusable comment component: blog comments and
	// discussion floors each own one instance.
	commentStore replyStore
	floorStore   replyStore

	discussions map[uuid.UUID]*storedDiscussion
}

func NewService(permissions Permissions, names Names) *Service {
	return &Service{
		permissions:  permissions,
		names:        names,
		posts:        map[uuid.UUID]*storedPost{},
		postBySlug:   map[string]uuid.UUID{},
		postVotes:    map[uuid.UUID]map[uuid.UUID]string{},
		commentStore: newReplyStore(teamModel.PermBlogModerate, EntityComment),
		floorStore:   newReplyStore(teamModel.PermDiscussionModerate, EntityDiscussionPost),
		discussions:  map[uuid.UUID]*storedDiscussion{},
	}
}

func (s *Service) canManageTrash(ctx context.Context, actor uuid.UUID) bool {
	if s.transaction != nil {
		allowed, err := teamModel.HasAdminPermission(ctx, s.transaction, actor, "admin.trash.manage")
		return err == nil && allowed
	}
	if s.permissions != nil && s.permissions.IsPlatformAdmin(actor) {
		return true
	}
	resolver, ok := s.permissions.(interface {
		AdminPermissions(context.Context, uuid.UUID) ([]string, error)
	})
	if !ok {
		return false
	}
	permissions, err := resolver.AdminPermissions(ctx, actor)
	if err != nil {
		return false
	}
	for _, code := range permissions {
		if code == "admin.trash.manage" {
			return true
		}
	}
	return false
}

type PostUpdate struct {
	Title      *string
	Body       *string
	Visibility *Visibility
	Reason     string
}

type PostSettings struct {
	Pinned         *bool
	CommentsLocked *bool
	Reason         string
}

type PostQuery struct {
	ListQuery
	TeamID        *uuid.UUID
	Visibility    *Visibility
	CreatedFrom   *time.Time
	CreatedBefore *time.Time
}

func (s *Service) CreatePost(actor uuid.UUID, input PostInput) (Post, []PostRevision, error) {
	if s.db != nil {
		var dbResult0 Post
		var dbResult1 []PostRevision
		var dbResult2 error
		databaseError := s.runDatabase("", actor, true, "CreatePost", "", func(rows *Service) error {
			dbResult0, dbResult1, dbResult2 = rows.CreatePost(actor, input)
			return dbResult2
		})
		if databaseError != nil {
			return dbResult0, dbResult1, databaseError
		}
		return dbResult0, dbResult1, dbResult2
	}

	input.Slug = strings.ToLower(strings.TrimSpace(input.Slug))
	input.Title = strings.TrimSpace(input.Title)
	if input.Visibility == "" {
		input.Visibility = VisibilityPublic
	}
	if actor == uuid.Nil || !slugPattern.MatchString(input.Slug) || !validTitle(input.Title) ||
		!validBody(input.Body) || !validVisibility(input.Visibility) {
		return Post{}, nil, ErrInvalidInput
	}
	if input.TeamID == uuid.Nil {
		input.TeamID = uuid.Nil
	}
	// Tier gate: personal blogs in the global domain default-allow for active
	// users (explicit deny overrides still block); team-domain blogs require
	// the blog.create role bit.
	if input.TeamID == uuid.Nil {
		if !s.permissions.AllowedByDefault(actor, input.TeamID, teamModel.PermBlogCreate) {
			return Post{}, nil, ErrForbidden
		}
	} else if !s.permissions.Authorized(actor, input.TeamID, teamModel.PermBlogCreate) {
		return Post{}, nil, ErrForbidden
	}
	now := time.Now().UTC()
	revision := PostRevision{
		ID: uuid.New(), RevisionNo: 1, Title: input.Title, Body: input.Body,
		State: StateActive, ChangedBy: actor,
		Reason: "create", CreatedAt: now,
	}
	stored := &storedPost{
		Post: Post{
			ID: uuid.New(), TeamID: input.TeamID, AuthorID: actor, Slug: input.Slug,
			Title: input.Title, Body: input.Body, Visibility: input.Visibility,
			ModerationState: ModerationPublished, CurrentRevisionID: revision.ID,
			RevisionNo: 1, CreatedAt: now, UpdatedAt: now,
		},
		revisions: []PostRevision{revision},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, taken := s.postBySlug[input.Slug]; taken {
		return Post{}, nil, ErrSlugExists
	}
	s.posts[stored.ID] = stored
	s.postBySlug[input.Slug] = stored.ID
	detail := map[string]any{"visibility": stored.Visibility}
	if stored.TeamID != uuid.Nil {
		detail["teamId"] = stored.TeamID
	}
	s.recordOperationLocked(EntityPost, stored.ID, stored.Slug, ActionCreate, actor, "create", detail)
	return stored.Post.withHydratedMeta(s.names, s.postVoteSummaryLocked(stored.ID, actor)), append([]PostRevision(nil), stored.revisions...), nil
}

func (s *Service) Post(actor uuid.UUID, slug string) (Post, []PostRevision, error) {
	if s.db != nil {
		var dbResult0 Post
		var dbResult1 []PostRevision
		var dbResult2 error
		databaseError := s.runDatabase(slug, actor, false, "Post", "", func(rows *Service) error {
			dbResult0, dbResult1, dbResult2 = rows.Post(actor, slug)
			return dbResult2
		})
		if databaseError != nil {
			return dbResult0, dbResult1, databaseError
		}
		return dbResult0, dbResult1, dbResult2
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return Post{}, nil, err
	}
	if !s.canReadPostLocked(actor, stored) {
		return Post{}, nil, ErrNotFound
	}
	return stored.Post.withHydratedMeta(s.names, s.postVoteSummaryLocked(stored.ID, actor)), append([]PostRevision(nil), stored.revisions...), nil
}

func (s *Service) UpdatePost(actor uuid.UUID, slug string, update PostUpdate) (Post, []PostRevision, error) {
	if s.db != nil {
		var dbResult0 Post
		var dbResult1 []PostRevision
		var dbResult2 error
		databaseError := s.runDatabase(slug, actor, true, "UpdatePost", update.Reason, func(rows *Service) error {
			dbResult0, dbResult1, dbResult2 = rows.UpdatePost(actor, slug, update)
			return dbResult2
		})
		if databaseError != nil {
			return dbResult0, dbResult1, databaseError
		}
		return dbResult0, dbResult1, dbResult2
	}

	if !optionalReason(update.Reason) {
		return Post{}, nil, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return Post{}, nil, err
	}
	if actor != stored.AuthorID {
		return Post{}, nil, ErrForbidden
	}
	if stored.DeletedAt != nil {
		return Post{}, nil, ErrNotFound
	}
	next := stored.revisions[len(stored.revisions)-1]
	if update.Title != nil {
		next.Title = strings.TrimSpace(*update.Title)
	}
	if update.Body != nil {
		next.Body = *update.Body
	}
	visibility := stored.Visibility
	if update.Visibility != nil {
		visibility = *update.Visibility
	}
	if !validTitle(next.Title) || !validBody(next.Body) || !validVisibility(visibility) {
		return Post{}, nil, ErrInvalidInput
	}
	contentChanged := next.Title != stored.Title || next.Body != stored.Body
	visibilityChanged := visibility != stored.Visibility
	if !contentChanged && !visibilityChanged {
		return stored.Post.withHydratedMeta(s.names, s.postVoteSummaryLocked(stored.ID, actor)), append([]PostRevision(nil), stored.revisions...), nil
	}
	now := time.Now().UTC()
	stored.Visibility = visibility
	if !contentChanged {
		stored.UpdatedAt = now
		return stored.Post.withHydratedMeta(s.names, s.postVoteSummaryLocked(stored.ID, actor)), append([]PostRevision(nil), stored.revisions...), nil
	}
	revision := PostRevision{
		ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Title: next.Title,
		Body: next.Body, State: StateActive,
		ChangedBy: actor, Reason: strings.TrimSpace(update.Reason), CreatedAt: now,
	}
	stored.revisions[len(stored.revisions)-1].State = StateSuperseded
	stored.revisions = append(stored.revisions, revision)
	stored.Title, stored.Body = revision.Title, revision.Body
	stored.CurrentRevisionID = revision.ID
	stored.RevisionNo = revision.RevisionNo
	stored.UpdatedAt = now
	s.recordOperationLocked(EntityPost, stored.ID, stored.Slug, ActionUpdate, actor, revision.Reason, map[string]any{
		"revisionNo": revision.RevisionNo,
	})
	return stored.Post.withHydratedMeta(s.names, s.postVoteSummaryLocked(stored.ID, actor)), append([]PostRevision(nil), stored.revisions...), nil
}

// DeletePost retracts the blog (logical delete); privileged write requiring a
// non-empty reason.  The author or a domain moderator may retract.
func (s *Service) DeletePost(actor uuid.UUID, slug, reason string) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(slug, actor, true, "DeletePost", reason, func(rows *Service) error {
			dbResult0 = rows.DeletePost(actor, slug, reason)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	if !validReason(reason) {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return err
	}
	if !s.canManagePostLocked(actor, stored) {
		return ErrForbidden
	}
	if stored.DeletedAt != nil {
		return nil
	}
	now := time.Now().UTC()
	stored.DeletedAt = &now
	stored.UpdatedAt = now
	stored.revisions[len(stored.revisions)-1].State = StateRetracted
	s.recordOperationLocked(EntityPost, stored.ID, stored.Slug, ActionRetract, actor, reason, nil)
	return nil
}

// RestorePost un-retracts a blog by creating a new active revision.
func (s *Service) RestorePost(actor uuid.UUID, slug, reason string) (Post, []PostRevision, error) {
	return s.restorePost(context.Background(), actor, slug, reason, false)
}

// RestorePostFromTrash restores a deleted blog for a caller with the site
// trash capability, appending the same immutable revision as ordinary restore.
func (s *Service) RestorePostFromTrash(ctx context.Context, actor uuid.UUID, slug, reason string) (Post, []PostRevision, error) {
	return s.restorePost(ctx, actor, slug, reason, true)
}

func (s *Service) restorePost(ctx context.Context, actor uuid.UUID, slug, reason string, trashMode bool) (Post, []PostRevision, error) {
	if s.db != nil {
		var dbResult0 Post
		var dbResult1 []PostRevision
		var dbResult2 error
		action := "RestorePost"
		if trashMode {
			action = "RestorePostFromTrash"
		}
		databaseError := s.runDatabaseContext(ctx, slug, actor, true, action, reason, func(rows *Service) error {
			dbResult0, dbResult1, dbResult2 = rows.restorePost(ctx, actor, slug, reason, trashMode)
			return dbResult2
		})
		if databaseError != nil {
			return dbResult0, dbResult1, databaseError
		}
		return dbResult0, dbResult1, dbResult2
	}

	if !validReason(reason) {
		return Post{}, nil, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return Post{}, nil, err
	}
	if trashMode {
		if stored.DeletedAt == nil {
			return Post{}, nil, ErrNotFound
		}
		if !s.canManageTrash(ctx, actor) {
			return Post{}, nil, ErrForbidden
		}
	} else if stored.DeletedAt != nil && (s.permissions == nil || !s.permissions.IsPlatformAdmin(actor)) {
		return Post{}, nil, ErrForbidden
	}
	if stored.DeletedAt == nil && !s.canManagePostLocked(actor, stored) {
		return Post{}, nil, ErrForbidden
	}
	if stored.DeletedAt == nil {
		return stored.Post, append([]PostRevision(nil), stored.revisions...), nil
	}
	now := time.Now().UTC()
	last := stored.revisions[len(stored.revisions)-1]
	revision := PostRevision{
		ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Title: last.Title,
		Body: last.Body, State: StateActive,
		ChangedBy: actor, Reason: strings.TrimSpace(reason), CreatedAt: now,
	}
	stored.revisions = append(stored.revisions, revision)
	stored.DeletedAt = nil
	stored.CurrentRevisionID = revision.ID
	stored.RevisionNo = revision.RevisionNo
	stored.UpdatedAt = now
	s.recordOperationLocked(EntityPost, stored.ID, stored.Slug, ActionRestore, actor, reason, map[string]any{
		"revisionNo": revision.RevisionNo,
	})
	return stored.Post, append([]PostRevision(nil), stored.revisions...), nil
}

// RestorePostRevision creates a new revision copied from a historical one.
func (s *Service) RestorePostRevision(actor uuid.UUID, slug string, revisionID uuid.UUID, reason string) (Post, []PostRevision, error) {
	if s.db != nil {
		var dbResult0 Post
		var dbResult1 []PostRevision
		var dbResult2 error
		databaseError := s.runDatabase(slug, actor, true, "RestorePostRevision", reason, func(rows *Service) error {
			dbResult0, dbResult1, dbResult2 = rows.RestorePostRevision(actor, slug, revisionID, reason)
			return dbResult2
		})
		if databaseError != nil {
			return dbResult0, dbResult1, databaseError
		}
		return dbResult0, dbResult1, dbResult2
	}

	if !validReason(reason) {
		return Post{}, nil, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return Post{}, nil, err
	}
	if stored.DeletedAt != nil {
		return Post{}, nil, ErrForbidden
	}
	if actor != stored.AuthorID {
		return Post{}, nil, ErrForbidden
	}
	for _, historical := range stored.revisions {
		if historical.ID != revisionID {
			continue
		}
		now := time.Now().UTC()
		revision := PostRevision{
			ID: uuid.New(), RevisionNo: len(stored.revisions) + 1, Title: historical.Title,
			Body: historical.Body, State: StateActive,
			ChangedBy: actor, Reason: strings.TrimSpace(reason), CreatedAt: now,
		}
		stored.revisions[len(stored.revisions)-1].State = StateSuperseded
		stored.revisions = append(stored.revisions, revision)
		stored.Title, stored.Body = revision.Title, revision.Body
		stored.CurrentRevisionID = revision.ID
		stored.RevisionNo = revision.RevisionNo
		stored.DeletedAt = nil
		stored.UpdatedAt = now
		s.recordOperationLocked(EntityPost, stored.ID, stored.Slug, ActionRevisionRestore, actor, reason, map[string]any{
			"fromRevisionNo": historical.RevisionNo, "toRevisionNo": revision.RevisionNo,
		})
		return stored.Post, append([]PostRevision(nil), stored.revisions...), nil
	}
	return Post{}, nil, ErrNotFound
}

// ModeratePost lets domain moderators (blog.moderate) force a blog into
// hidden/removed/published; the moderation tier overrides author visibility
// choices but never edits content.
func (s *Service) ModeratePost(actor uuid.UUID, slug string, state ModerationState, reason string) (Post, error) {
	if s.db != nil {
		var dbResult0 Post
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "ModeratePost", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.ModeratePost(actor, slug, state, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if !validReason(reason) || !validModerationState(state) {
		return Post{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return Post{}, err
	}
	if !s.permissions.Authorized(actor, stored.TeamID, teamModel.PermBlogModerate) {
		return Post{}, ErrForbidden
	}
	if stored.ModerationState == state {
		return stored.Post, nil
	}
	now := time.Now().UTC()
	stored.ModerationState = state
	stored.UpdatedAt = now
	return stored.Post, nil
}

// SetPostExposure lifts a domain/personal blog to site-wide visibility (or
// restores the domain wall); platform administrators only, reason required.
func (s *Service) SetPostExposure(actor uuid.UUID, slug string, exposed bool, reason string) (Post, error) {
	if s.db != nil {
		var dbResult0 Post
		var dbResult1 error
		databaseError := s.runDatabase(slug, actor, true, "SetPostExposure", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.SetPostExposure(actor, slug, exposed, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if !validReason(reason) {
		return Post{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return Post{}, err
	}
	if !s.permissions.IsPlatformAdmin(actor) {
		return Post{}, ErrForbidden
	}
	if stored.IsGloballyExposed == exposed {
		return stored.Post, nil
	}
	stored.IsGloballyExposed = exposed
	stored.UpdatedAt = time.Now().UTC()
	return stored.Post, nil
}

// SetPostSettings changes independently controlled, platform-admin-only blog settings.
func (s *Service) SetPostSettings(actor uuid.UUID, slug string, settings PostSettings) (Post, error) {
	if s.db != nil {
		var post Post
		err := s.runDatabase(slug, actor, true, "SetPostSettings", settings.Reason, func(rows *Service) error {
			var changed bool
			var err error
			post, changed, err = rows.applyPostSettings(actor, slug, settings)
			if err == nil && !changed {
				return errNoPostSettingsChange
			}
			return err
		})
		if errors.Is(err, errNoPostSettingsChange) {
			return post, nil
		}
		return post, err
	}
	post, _, err := s.applyPostSettings(actor, slug, settings)
	return post, err
}

func (s *Service) applyPostSettings(actor uuid.UUID, slug string, settings PostSettings) (Post, bool, error) {
	if (settings.Pinned == nil && settings.CommentsLocked == nil) || !validReason(settings.Reason) {
		return Post{}, false, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.permissions == nil || !s.permissions.IsPlatformAdmin(actor) {
		return Post{}, false, ErrForbidden
	}
	stored, err := s.postBySlugLocked(slug)
	if err != nil {
		return Post{}, false, err
	}
	changed := false
	if settings.Pinned != nil && stored.IsPinned != *settings.Pinned {
		stored.IsPinned = *settings.Pinned
		changed = true
	}
	if settings.CommentsLocked != nil && stored.CommentsLocked != *settings.CommentsLocked {
		stored.CommentsLocked = *settings.CommentsLocked
		changed = true
	}
	if changed {
		stored.UpdatedAt = time.Now().UTC()
	}
	return stored.Post, changed, nil
}

type PostListItem struct {
	Post
}

func (s *Service) ListPosts(actor uuid.UUID, query PostQuery) (Page, error) {
	if query.Visibility != nil && !validVisibility(*query.Visibility) {
		return Page{}, ErrInvalidInput
	}
	if s.db != nil {
		return s.listPostsSQL(actor, query)
	}

	normalized, offset, err := normalizeListQuery(query.ListQuery)
	if err != nil {
		return Page{}, err
	}
	query.ListQuery = normalized
	if query.Sort != "createdAt" && query.Sort != "updatedAt" && query.Sort != "title" {
		return Page{}, ErrInvalidInput
	}
	s.mu.RLock()
	items := make([]storedPost, 0, len(s.posts))
	for _, stored := range s.posts {
		if !s.postListableLocked(actor, stored, query) {
			continue
		}
		if query.CreatedFrom != nil && stored.CreatedAt.Before(*query.CreatedFrom) || query.CreatedBefore != nil && !stored.CreatedAt.Before(*query.CreatedBefore) {
			continue
		}
		items = append(items, *stored)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].IsPinned != items[j].IsPinned {
			return items[i].IsPinned
		}
		cmp := comparePosts(items[i], items[j], query.Sort)
		if query.Order == "desc" {
			return cmp > 0
		}
		return cmp < 0
	})
	out := make([]PostListItem, 0, query.Limit)
	offset = min(offset, len(items))
	end := offset + min(query.Limit, len(items)-offset)
	for index := offset; index < len(items) && index < end; index++ {
		item := PostListItem{Post: items[index].Post.withHydratedMeta(s.names, s.postVoteSummaryLocked(items[index].ID, actor))}
		item.Body = ""
		out = append(out, item)
	}
	s.mu.RUnlock()
	next := ""
	if end < len(items) {
		next = encodeCursor(end)
	}
	return Page{Items: out, NextCursor: next, Total: len(items), Page: query.Page, PageSize: query.PageSize}, nil
}

// comparePosts returns -1 when a sorts before b in ascending order; ties
// break deterministically on ID.
func comparePosts(a, b storedPost, key string) int {
	switch key {
	case "title":
		if c := strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)); c != 0 {
			return c
		}
	case "updatedAt":
		if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
			return c
		}
	default:
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
	}
	return strings.Compare(a.ID.String(), b.ID.String())
}

func (s *Service) postListableLocked(actor uuid.UUID, stored *storedPost, query PostQuery) bool {
	if stored.DeletedAt != nil {
		return false
	}
	// Authors always see their own blogs (any moderation state); everyone
	// else only sees published ones within their tier.
	if actor != stored.AuthorID && stored.ModerationState != ModerationPublished {
		return false
	}
	if !s.canReadPostLocked(actor, stored) {
		return false
	}
	if query.TeamID != nil && *query.TeamID != stored.TeamID {
		return false
	}
	if query.AuthorID != uuid.Nil && query.AuthorID != stored.AuthorID {
		return false
	}
	if query.Visibility != nil && *query.Visibility != stored.Visibility {
		return false
	}
	if needle := strings.ToLower(query.Q); needle != "" {
		if !strings.Contains(strings.ToLower(stored.Title), needle) &&
			!strings.Contains(strings.ToLower(stored.Body), needle) {
			return false
		}
	}
	return true
}

// canReadPostLocked enforces the three visibility tiers: public (site-wide),
// domain (role bitmap in the owning domain), private (author only).
func (s *Service) canReadPostLocked(actor uuid.UUID, stored *storedPost) bool {
	if actor == stored.AuthorID {
		return true
	}
	// Retracted blogs stay visible to their author and moderators only.
	if stored.DeletedAt != nil {
		return s.permissions.Authorized(actor, stored.TeamID, teamModel.PermBlogModerate)
	}
	if stored.ModerationState != ModerationPublished {
		// Hidden/removed blogs stay visible to moderators only.
		return s.permissions.Authorized(actor, stored.TeamID, teamModel.PermBlogModerate)
	}
	switch stored.Visibility {
	case VisibilityPublic:
		return true
	case VisibilityTeam:
		if stored.IsGloballyExposed {
			return true
		}
		return s.permissions.Authorized(actor, stored.TeamID, teamModel.PermBlogView)
	default:
		return false
	}
}

func (s *Service) canManagePostLocked(actor uuid.UUID, stored *storedPost) bool {
	if actor == stored.AuthorID {
		return true
	}
	return s.permissions.Authorized(actor, stored.TeamID, teamModel.PermBlogModerate)
}

func (s *Service) postBySlugLocked(slug string) (*storedPost, error) {
	id, ok := s.postBySlug[strings.ToLower(strings.TrimSpace(slug))]
	if !ok {
		return nil, ErrNotFound
	}
	return s.posts[id], nil
}
