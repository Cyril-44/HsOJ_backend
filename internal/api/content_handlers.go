package api

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/content"
	"hsoj/internal/platform/httpx"
)

func (s *Server) writeContentError(w http.ResponseWriter, r *http.Request, err error) {
	switch err {
	case content.ErrInvalidInput:
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid content request", nil)
	case content.ErrSlugExists:
		httpx.Fail(w, r, http.StatusConflict, "slug_exists", "slug already exists", nil)
	case content.ErrNotFound:
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "content resource not found", nil)
	case content.ErrLocked:
		httpx.Fail(w, r, http.StatusConflict, "discussion_locked", "discussion is locked; floors are frozen", nil)
	case content.ErrCommentsLocked:
		httpx.Fail(w, r, http.StatusConflict, "blog_comments_locked", "new blog comments are disabled", nil)
	case content.ErrForbidden:
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "permission denied", nil)
	default:
		httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "content operation failed", nil)
	}
}

// pathUUID parses a uuid path parameter.
func pathUUID(r *http.Request, name string) (uuid.UUID, error) {
	return uuid.Parse(chi.URLParam(r, name))
}

// contentListQuery parses the shared comment/blog search-and-sort contract:
// q (markdown substring), sort, order, limit, cursor, authorId, parentId.
func contentListQuery(r *http.Request) content.ListQuery {
	params := r.URL.Query()
	query := content.ListQuery{
		Q: params.Get("q"), Sort: params.Get("sort"), Order: params.Get("order"),
		Cursor: params.Get("cursor"), View: params.Get("view"),
	}
	if params.Get("page") != "" || params.Get("pageSize") != "" {
		query.Page, query.PageSize = parsePageParams(r, 20, 100)
	}
	if raw := params.Get("limit"); raw != "" {
		if limit, err := strconv.Atoi(raw); err == nil {
			query.Limit = limit
		}
	}
	if raw := params.Get("authorId"); raw != "" {
		if id, err := uuid.Parse(raw); err == nil {
			query.AuthorID = id
		}
	}
	if raw := params.Get("parentId"); raw != "" {
		if id, err := uuid.Parse(raw); err == nil {
			query.ParentID = &id
		}
	}
	return query
}

func validReplyListFilters(r *http.Request) bool {
	params := r.URL.Query()
	for _, key := range []string{"authorId", "parentId"} {
		if raw := params.Get(key); raw != "" {
			if _, err := uuid.Parse(raw); err != nil {
				return false
			}
		}
	}
	return true
}

func parseRevisionNo(w http.ResponseWriter, r *http.Request) (int, bool) {
	n, err := strconv.Atoi(chi.URLParam(r, "revisionNo"))
	if err != nil || n < 1 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid revision number", nil)
		return 0, false
	}
	return n, true
}

// ---------------------------------------------------------------------------
// Blogs

func (s *Server) listPosts(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	query := content.PostQuery{ListQuery: contentListQuery(r)}
	var dateErr error
	query.CreatedFrom, query.CreatedBefore, dateErr = parseDirectoryDates(r.URL.Query())
	if dateErr != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", dateErr.Error(), nil)
		return
	}
	if raw := r.URL.Query().Get("teamId"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid teamId", nil)
			return
		}
		query.TeamID = &id
	}
	if raw := r.URL.Query().Get("visibility"); raw != "" {
		visibility := content.Visibility(raw)
		query.Visibility = &visibility
	}
	page, err := s.contentService.ListPosts(u.ID, query)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, page)
}

func (s *Server) createPost(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		TeamID     *uuid.UUID `json:"teamId"`
		Slug       string     `json:"slug"`
		Title      string     `json:"title"`
		Body       string     `json:"body"`
		Visibility string     `json:"visibility"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid blog request", nil)
		return
	}
	teamID := uuid.Nil
	if input.TeamID != nil {
		if *input.TeamID == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid teamId", nil)
			return
		}
		teamID = *input.TeamID
	}
	post, revisions, err := s.contentService.CreatePost(u.ID, content.PostInput{
		TeamID: teamID, Slug: input.Slug, Title: input.Title,
		Body: input.Body, Visibility: content.Visibility(input.Visibility),
	})
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"post": post, "revisions": blogRevisionResponse(u.ID, post, revisions)})
}

func (s *Server) getPost(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	post, err := s.contentService.PostCurrent(u.ID, chi.URLParam(r, "slug"))
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"post": post, "revisions": []content.PostRevision{}})
}

func blogRevisionResponse(actor uuid.UUID, post content.Post, revisions []content.PostRevision) []content.PostRevision {
	if actor != post.AuthorID {
		return []content.PostRevision{}
	}
	return revisions
}

func (s *Server) updatePost(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Title      *string `json:"title"`
		Body       *string `json:"body"`
		Visibility *string `json:"visibility"`
		Reason     string  `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid blog update", nil)
		return
	}
	update := content.PostUpdate{Title: input.Title, Body: input.Body, Reason: input.Reason}
	if input.Visibility != nil {
		visibility := content.Visibility(*input.Visibility)
		update.Visibility = &visibility
	}
	post, revisions, err := s.contentService.UpdatePost(u.ID, chi.URLParam(r, "slug"), update)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"post": post, "revisions": blogRevisionResponse(u.ID, post, revisions)})
}

func (s *Server) deletePost(w http.ResponseWriter, r *http.Request) {
	s.postReasonAction(w, r, func(actor uuid.UUID, slug, reason string) error {
		return s.contentService.DeletePost(actor, slug, reason)
	}, nil)
}

func (s *Server) restorePost(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid restore request", nil)
		return
	}
	post, revisions, err := s.contentService.RestorePost(u.ID, chi.URLParam(r, "slug"), input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"post": post, "revisions": blogRevisionResponse(u.ID, post, revisions)})
}

func (s *Server) postRevisions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	page, size := parsePageParams(r, 20, 100)
	history, err := s.contentService.PostRevisionPage(u.ID, chi.URLParam(r, "slug"), page, size)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, history)
}

func (s *Server) postRevision(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	n, ok := parseRevisionNo(w, r)
	if !ok {
		return
	}
	revision, err := s.contentService.PostRevisionNumber(u.ID, chi.URLParam(r, "slug"), n)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"revision": revision})
}

func (s *Server) restorePostRevision(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	revisionID, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid revision id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid revision restore request", nil)
		return
	}
	post, revisions, err := s.contentService.RestorePostRevision(u.ID, chi.URLParam(r, "slug"), revisionID, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"post": post, "revisions": blogRevisionResponse(u.ID, post, revisions)})
}

func (s *Server) updatePostSettings(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Pinned         *bool  `json:"pinned"`
		CommentsLocked *bool  `json:"commentsLocked"`
		Reason         string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid blog settings", nil)
		return
	}
	post, err := s.contentService.SetPostSettings(u.ID, chi.URLParam(r, "slug"), content.PostSettings{
		Pinned: input.Pinned, CommentsLocked: input.CommentsLocked, Reason: input.Reason,
	})
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"isPinned": post.IsPinned, "commentsLocked": post.CommentsLocked,
	})
}

func (s *Server) moderatePost(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid moderation request", nil)
		return
	}
	post, err := s.contentService.ModeratePost(u.ID, chi.URLParam(r, "slug"), content.ModerationState(input.State), input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"post": post})
}

func (s *Server) setPostVote(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Vote string `json:"vote"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid vote request", nil)
		return
	}
	summary, err := s.contentService.SetPostVote(u.ID, chi.URLParam(r, "slug"), input.Vote)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, summary)
}

// postReasonAction reads {"reason":...} bodies for DELETE handlers.
func (s *Server) postReasonAction(w http.ResponseWriter, r *http.Request, run func(actor uuid.UUID, slug, reason string) error, _ any) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "reason is required", nil)
		return
	}
	if err := run(u.ID, chi.URLParam(r, "slug"), input.Reason); err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true})
}

// ---------------------------------------------------------------------------
// Blog comments (shared comment component, part one)

func (s *Server) listPostComments(w http.ResponseWriter, r *http.Request) {
	if !validReplyListFilters(r) {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid comment filters", nil)
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	page, err := s.contentService.ListComments(u.ID, chi.URLParam(r, "slug"), contentListQuery(r))
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, page)
}

func (s *Server) getComment(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid comment id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, id, false) {
		return
	}
	view, err := s.contentService.Comment(u.ID, id)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) createComment(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		ParentID uuid.UUID `json:"parentId"`
		Body     string    `json:"body"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid comment", nil)
		return
	}
	view, err := s.contentService.CreateComment(u.ID, chi.URLParam(r, "slug"), input.ParentID, input.Body)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, view)
}

func (s *Server) updateComment(w http.ResponseWriter, r *http.Request) {
	s.updateReply(w, r, func(actor, id uuid.UUID, body, reason string) (any, error) {
		return s.contentService.UpdateComment(actor, id, body, reason)
	})
}

func (s *Server) deleteComment(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	commentID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid comment id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, commentID, false) {
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "reason is required", nil)
		return
	}
	if err := s.contentService.DeleteComment(u.ID, commentID, input.Reason); err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) restoreComment(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	commentID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid comment id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, commentID, false) {
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid restore request", nil)
		return
	}
	view, err := s.contentService.RestoreComment(u.ID, commentID, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) commentRevisions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	commentID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid comment id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, commentID, false) {
		return
	}
	page, size := parsePageParams(r, 20, 100)
	history, err := s.contentService.ReplyRevisionPage(u.ID, commentID, false, page, size)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, history)
}

func (s *Server) commentRevision(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid comment id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, id, false) {
		return
	}
	n, ok := parseRevisionNo(w, r)
	if !ok {
		return
	}
	revision, err := s.contentService.ReplyRevisionNumber(u.ID, id, false, n)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"revision": revision})
}

func (s *Server) restoreCommentRevision(w http.ResponseWriter, r *http.Request) {
	s.restoreReplyRevision(w, r, func(actor, id, revisionID uuid.UUID, reason string) (any, error) {
		return s.contentService.RestoreCommentRevision(actor, id, revisionID, reason)
	})
}

// updateReply is the shared PATCH body for comments and floors.
func (s *Server) updateReply(w http.ResponseWriter, r *http.Request, run func(actor, id uuid.UUID, body, reason string) (any, error)) {
	u, _ := s.auth.ContextUser(r.Context())
	replyID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid reply id", nil)
		return
	}
	floor := chi.URLParam(r, "discussionId") != ""
	if !s.requireReplyRouteParent(w, r, u.ID, replyID, floor) {
		return
	}
	var input struct {
		Body   string `json:"body"`
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid reply update", nil)
		return
	}
	view, err := run(u.ID, replyID, input.Body, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) restoreReplyRevision(w http.ResponseWriter, r *http.Request, run func(actor, id, revisionID uuid.UUID, reason string) (any, error)) {
	u, _ := s.auth.ContextUser(r.Context())
	replyID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid reply id", nil)
		return
	}
	floor := chi.URLParam(r, "discussionId") != ""
	if !s.requireReplyRouteParent(w, r, u.ID, replyID, floor) {
		return
	}
	revisionID, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid revision id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid revision restore request", nil)
		return
	}
	view, err := run(u.ID, replyID, revisionID, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

// ---------------------------------------------------------------------------
// Discussions (tieba mode)

func (s *Server) listDiscussions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	query := content.DiscussionQuery{ListQuery: contentListQuery(r)}
	var dateErr error
	query.CreatedFrom, query.CreatedBefore, dateErr = parseDirectoryDates(r.URL.Query())
	if dateErr != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", dateErr.Error(), nil)
		return
	}
	if raw := r.URL.Query().Get("teamId"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid teamId", nil)
			return
		}
		query.TeamID = &id
	}
	if raw := r.URL.Query().Get("pinned"); raw != "" {
		pinned := raw == "true"
		query.Pinned = &pinned
	}
	page, err := s.contentService.ListDiscussions(u.ID, query)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, page)
}

func (s *Server) createDiscussion(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		TeamID *uuid.UUID `json:"teamId"`
		Title  string     `json:"title"`
		Body   string     `json:"body"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion request", nil)
		return
	}
	teamID := uuid.Nil
	if input.TeamID != nil {
		if *input.TeamID == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid teamId", nil)
			return
		}
		teamID = *input.TeamID
	}
	discussion, revisions, err := s.contentService.CreateDiscussion(u.ID, content.DiscussionInput{
		TeamID: teamID, Title: input.Title, Body: input.Body,
	})
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"discussion": discussion, "revisions": revisions})
}

func (s *Server) discussionAction(w http.ResponseWriter, r *http.Request, run func() (any, error)) {
	payload, err := run()
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, payload)
}

func (s *Server) getDiscussion(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion id", nil)
		return
	}
	discussion, err := s.contentService.DiscussionCurrent(u.ID, discussionID)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"discussion": discussion, "revisions": []content.DiscussionRevision{}})
}

func (s *Server) updateDiscussion(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion id", nil)
		return
	}
	var input struct {
		Title  *string `json:"title"`
		Body   *string `json:"body"`
		Reason string  `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion update", nil)
		return
	}
	discussion, revisions, err := s.contentService.UpdateDiscussion(u.ID, discussionID, content.DiscussionUpdate{
		Title: input.Title, Body: input.Body, Reason: input.Reason,
	})
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"discussion": discussion, "revisions": revisions})
}

func (s *Server) deleteDiscussion(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "reason is required", nil)
		return
	}
	if err := s.contentService.DeleteDiscussion(u.ID, discussionID, input.Reason); err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) restoreDiscussion(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid restore request", nil)
		return
	}
	discussion, revisions, err := s.contentService.RestoreDiscussion(u.ID, discussionID, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"discussion": discussion, "revisions": revisions})
}

func (s *Server) discussionRevisions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion id", nil)
		return
	}
	page, size := parsePageParams(r, 20, 100)
	history, err := s.contentService.DiscussionRevisionPage(u.ID, discussionID, page, size)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, history)
}

func (s *Server) discussionRevision(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid discussion id", nil)
		return
	}
	n, ok := parseRevisionNo(w, r)
	if !ok {
		return
	}
	revision, err := s.contentService.DiscussionRevisionNumber(u.ID, id, n)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"revision": revision})
}

func (s *Server) restoreDiscussionRevision(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid id", nil)
		return
	}
	revisionID, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid revision id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid revision restore request", nil)
		return
	}
	discussion, revisions, err := s.contentService.RestoreDiscussionRevision(u.ID, discussionID, revisionID, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"discussion": discussion, "revisions": revisions})
}

func (s *Server) lockDiscussion(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid id", nil)
		return
	}
	var input struct {
		Locked bool   `json:"locked"`
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid lock request", nil)
		return
	}
	discussion, err := s.contentService.SetDiscussionLock(u.ID, discussionID, input.Locked, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"discussion": discussion})
}

func (s *Server) pinDiscussion(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid id", nil)
		return
	}
	var input struct {
		Pinned bool   `json:"pinned"`
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid pin request", nil)
		return
	}
	discussion, err := s.contentService.SetDiscussionPin(u.ID, discussionID, input.Pinned, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"discussion": discussion})
}

func (s *Server) moderateDiscussion(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid id", nil)
		return
	}
	var input struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid moderation request", nil)
		return
	}
	discussion, err := s.contentService.ModerateDiscussion(u.ID, discussionID, content.ModerationState(input.State), input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"discussion": discussion})
}

func (s *Server) listFloors(w http.ResponseWriter, r *http.Request) {
	if !validReplyListFilters(r) {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid floor filters", nil)
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion id", nil)
		return
	}
	page, err := s.contentService.ListFloors(u.ID, id, contentListQuery(r))
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, page)
}

func (s *Server) getFloor(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid floor id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, id, true) {
		return
	}
	view, err := s.contentService.Floor(u.ID, id)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) createFloor(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion id", nil)
		return
	}
	var input struct {
		ParentID uuid.UUID `json:"parentId"`
		Body     string    `json:"body"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid floor request", nil)
		return
	}
	view, err := s.contentService.CreateFloor(u.ID, id, input.ParentID, input.Body)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, view)
}

// postOperations returns the immutable audit trail of one blog.
func (s *Server) postOperations(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	operations, err := s.contentService.PostOperations(u.ID, chi.URLParam(r, "slug"))
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": operations})
}

// discussionOperations returns the immutable audit trail of one thread.
func (s *Server) discussionOperations(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	discussionID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid discussion id", nil)
		return
	}
	operations, err := s.contentService.DiscussionOperations(u.ID, discussionID)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": operations})
}

// commentOperations / floorOperations return per-reply audit trails.
func (s *Server) commentOperations(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	replyID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid comment id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, replyID, false) {
		return
	}
	operations, err := s.contentService.CommentOperations(u.ID, replyID)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": operations})
}

func (s *Server) floorOperations(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	replyID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid floor id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, replyID, true) {
		return
	}
	operations, err := s.contentService.FloorOperations(u.ID, replyID)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": operations})
}

func (s *Server) updateFloor(w http.ResponseWriter, r *http.Request) {
	s.updateReply(w, r, func(actor, id uuid.UUID, body, reason string) (any, error) {
		return s.contentService.UpdateFloor(actor, id, body, reason)
	})
}

func (s *Server) deleteFloor(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	floorID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, floorID, true) {
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "reason is required", nil)
		return
	}
	if err := s.contentService.DeleteFloor(u.ID, floorID, input.Reason); err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) restoreFloor(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	floorID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, floorID, true) {
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid restore request", nil)
		return
	}
	view, err := s.contentService.RestoreFloor(u.ID, floorID, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) setCommentReaction(w http.ResponseWriter, r *http.Request) {
	s.setReplyReaction(w, r, false)
}

func (s *Server) setFloorReaction(w http.ResponseWriter, r *http.Request) {
	s.setReplyReaction(w, r, true)
}

func (s *Server) setReplyReaction(w http.ResponseWriter, r *http.Request, floor bool) {
	u, _ := s.auth.ContextUser(r.Context())
	replyID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, replyID, floor) {
		return
	}
	var input struct {
		Emoji   string `json:"emoji"`
		Reacted *bool  `json:"reacted"`
	}
	if decode(r, &input) != nil || input.Reacted == nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid reaction request", nil)
		return
	}
	var reactions []content.ReactionSummary
	if floor {
		reactions, err = s.contentService.SetFloorReaction(u.ID, replyID, input.Emoji, *input.Reacted)
	} else {
		reactions, err = s.contentService.SetCommentReaction(u.ID, replyID, input.Emoji, *input.Reacted)
	}
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"reactions": reactions,
	})
}

func (s *Server) floorRevisions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	floorID, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, floorID, true) {
		return
	}
	page, size := parsePageParams(r, 20, 100)
	history, err := s.contentService.ReplyRevisionPage(u.ID, floorID, true, page, size)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, history)
}

func (s *Server) floorRevision(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := pathUUID(r, "id")
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid floor id", nil)
		return
	}
	if !s.requireReplyRouteParent(w, r, u.ID, id, true) {
		return
	}
	n, ok := parseRevisionNo(w, r)
	if !ok {
		return
	}
	revision, err := s.contentService.ReplyRevisionNumber(u.ID, id, true, n)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"revision": revision})
}

func (s *Server) restoreFloorRevision(w http.ResponseWriter, r *http.Request) {
	s.restoreReplyRevision(w, r, func(actor, id, revisionID uuid.UUID, reason string) (any, error) {
		return s.contentService.RestoreFloorRevision(actor, id, revisionID, reason)
	})
}

// validateReplyRouteParent binds the reply ID to the parent named in the URL.
// The content service then performs the usual current-parent visibility and
// mutation checks against that same immutable target.
func (s *Server) validateReplyRouteParent(r *http.Request, actor, replyID uuid.UUID, floor bool) error {
	if floor {
		target, err := uuid.Parse(chi.URLParam(r, "discussionId"))
		if err != nil {
			return content.ErrNotFound
		}
		if _, err = s.contentService.DiscussionCurrent(actor, target); err != nil {
			return err
		}
		return s.contentService.ReplyBelongsTo(replyID, target, true)
	}
	post, err := s.contentService.PostCurrent(actor, chi.URLParam(r, "slug"))
	if err != nil {
		return err
	}
	return s.contentService.ReplyBelongsTo(replyID, post.ID, false)
}

func (s *Server) requireReplyRouteParent(w http.ResponseWriter, r *http.Request, actor, replyID uuid.UUID, floor bool) bool {
	if err := s.validateReplyRouteParent(r, actor, replyID, floor); err != nil {
		s.writeContentError(w, r, err)
		return false
	}
	return true
}
