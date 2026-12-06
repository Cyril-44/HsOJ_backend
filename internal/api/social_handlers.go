package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/social"
)

func (s *Server) socialReady(w http.ResponseWriter, r *http.Request) bool {
	if s.socialService == nil || s.socialService.DB == nil {
		httpx.Fail(w, r, 503, "social_unavailable", "community database is unavailable", nil)
		return false
	}
	return true
}
func (s *Server) socialError(w http.ResponseWriter, r *http.Request, err error) {
	status, code := 500, "internal_error"
	switch {
	case errors.Is(err, social.ErrInvalid):
		status, code = 400, "invalid_input"
	case errors.Is(err, social.ErrNotFound):
		status, code = 404, "not_found"
	case errors.Is(err, social.ErrForbidden):
		status, code = 403, "forbidden"
	case errors.Is(err, social.ErrConflict):
		status, code = 409, "version_conflict"
	default:
		slog.Error("social operation failed", "error", err)
	}
	httpx.Fail(w, r, status, code, code, nil)
}

func (s *Server) favorites(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if !actor.IsActive {
		httpx.Fail(w, r, http.StatusForbidden, "account_inactive", "active account required", nil)
		return
	}
	if r.Method == http.MethodGet {
		page, size := socialPage(r)
		out, err := s.socialService.Favorites(r.Context(), actor.ID, social.FavoriteOptions{
			Category: r.URL.Query().Get("category"), Sort: r.URL.Query().Get("sort"),
			Order: r.URL.Query().Get("order"), Query: r.URL.Query().Get("q"), Page: page, PageSize: size,
		})
		if err != nil {
			s.socialError(w, r, err)
			return
		}
		httpx.Write(w, r, http.StatusOK, out)
		return
	}
	var body struct {
		Path     string `json:"path"`
		Title    string `json:"title"`
		Category string `json:"category"`
		Saved    *bool  `json:"saved"`
	}
	if decode(r, &body) != nil || body.Saved == nil {
		s.socialError(w, r, social.ErrInvalid)
		return
	}
	input := social.FavoriteInput{Path: body.Path, Title: body.Title, Category: body.Category, Saved: *body.Saved}
	item, saved, err := s.socialService.SetFavorite(r.Context(), actor.ID, input)
	if err != nil {
		s.socialError(w, r, err)
		return
	}
	out := map[string]any{"saved": saved}
	if saved {
		out["item"] = item
	}
	httpx.Write(w, r, http.StatusOK, out)
}

func (s *Server) favoriteStatus(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if !actor.IsActive {
		httpx.Fail(w, r, http.StatusForbidden, "account_inactive", "active account required", nil)
		return
	}
	saved, err := s.socialService.FavoriteStatus(r.Context(), actor.ID, r.URL.Query().Get("path"))
	if err != nil {
		s.socialError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]bool{"saved": saved})
}

func socialID(r *http.Request, key string) uuid.UUID {
	id, _ := uuid.Parse(chi.URLParam(r, key))
	return id
}
func socialPage(r *http.Request) (int, int) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	return social.Bounds(page, size)
}
func (s *Server) pastes(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if r.Method == "GET" {
		page, size := socialPage(r)
		scope := r.URL.Query().Get("scope")
		if scope == "" {
			scope = "public"
		}
		out, err := s.socialService.Pastes(r.Context(), actor.ID, scope, r.URL.Query().Get("q"), page, size)
		if err != nil {
			s.socialError(w, r, err)
			return
		}
		httpx.Write(w, r, 200, out)
		return
	}
	var input social.PasteInput
	if decode(r, &input) != nil {
		s.socialError(w, r, social.ErrInvalid)
		return
	}
	id := socialID(r, "id")
	if r.Method == "DELETE" {
		out, err := s.socialService.DeletePaste(r.Context(), actor.ID, id, input.ExpectedVersion, input.Reason)
		if err != nil {
			s.socialError(w, r, err)
			return
		}
		httpx.Write(w, r, 200, out)
		return
	}
	if r.Method == "PATCH" && id == uuid.Nil {
		s.socialError(w, r, social.ErrInvalid)
		return
	}
	out, err := s.socialService.SavePaste(r.Context(), actor.ID, id, input)
	if err != nil {
		s.socialError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, out)
}
func (s *Server) paste(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	id := socialID(r, "id")
	version := 0
	if raw := chi.URLParam(r, "version"); raw != "" {
		var err error
		version, err = strconv.Atoi(raw)
		if err != nil || version < 1 {
			s.socialError(w, r, social.ErrInvalid)
			return
		}
	}
	out, err := s.socialService.Paste(r.Context(), actor.ID, id, version)
	if err != nil {
		s.socialError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, out)
}
func (s *Server) pasteHistory(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	page, size := socialPage(r)
	out, err := s.socialService.PasteHistory(r.Context(), actor.ID, socialID(r, "id"), page, size)
	if err != nil {
		s.socialError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, out)
}
func (s *Server) chatConversations(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if chi.URLParam(r, "userId") != "" {
		out, err := s.socialService.ConversationWith(r.Context(), actor.ID, socialID(r, "userId"))
		if err != nil {
			s.socialError(w, r, err)
			return
		}
		httpx.Write(w, r, 200, out)
		return
	}
	page, size := socialPage(r)
	out, err := s.socialService.Conversations(r.Context(), actor.ID, page, size)
	if err != nil {
		s.socialError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, out)
}
func (s *Server) chatMessages(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if r.Method == "GET" {
		before, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		if r.URL.Query().Get("before") == "" {
			before, err = 0, nil
		}
		if err != nil {
			s.socialError(w, r, social.ErrInvalid)
			return
		}
		_, size := socialPage(r)
		items, err := s.socialService.Messages(r.Context(), actor.ID, socialID(r, "id"), before, r.URL.Query().Get("q"), size)
		if err != nil {
			s.socialError(w, r, err)
			return
		}
		next := int64(0)
		if len(items) == size {
			next = items[len(items)-1].Sequence
		}
		httpx.Write(w, r, 200, map[string]any{"items": items, "nextBefore": next})
		return
	}
	var in struct {
		RecipientID uuid.UUID `json:"recipientId"`
		ClientID    uuid.UUID `json:"clientId"`
		Body        string    `json:"body"`
	}
	if decode(r, &in) != nil {
		s.socialError(w, r, social.ErrInvalid)
		return
	}
	out, err := s.socialService.Send(r.Context(), actor.ID, in.RecipientID, in.ClientID, in.Body)
	if err != nil {
		s.socialError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, out)
}
func (s *Server) chatEvents(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	if s.redis == nil {
		httpx.Fail(w, r, 503, "live_unavailable", "live notifications are unavailable", nil)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	subscription := s.redis.Subscribe(r.Context(), s.socialService.Prefix+actor.ID.String())
	defer subscription.Close()
	ready, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	_, err := subscription.Receive(ready)
	cancel()
	if err != nil {
		if social.IsChannelPermissionError(err) {
			_ = subscription.Close()
			s.chatEventsSQLFallback(w, r, actor.ID)
			return
		}
		httpx.Fail(w, r, 503, "live_unavailable", "live notifications are unavailable", nil)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	writeEvent(w, flusher, "chat.sync", map[string]bool{"sync": true})
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	lifetime := time.NewTimer(5 * time.Minute)
	defer lifetime.Stop()
	messages := subscription.Channel()
	controller := http.NewResponseController(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-lifetime.C:
			return // Fresh authentication on the next connection.
		case <-heartbeat.C:
			if !s.auth.IsActiveUser(actor.ID) {
				return
			}
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			writeEvent(w, flusher, "chat.ping", map[string]bool{"ping": true})
		case message, ok := <-messages:
			if !ok {
				return
			}
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			writeEvent(w, flusher, "chat.changed", map[string]string{"notice": message.Payload})
		}
	}
}

func (s *Server) chatEventsSQLFallback(w http.ResponseWriter, r *http.Request, actorID uuid.UUID) {
	initCtx, initCancel := context.WithTimeout(r.Context(), 3*time.Second)
	known, err := s.socialService.ConversationSequences(initCtx, actorID)
	initCancel()
	if err != nil {
		httpx.Fail(w, r, 503, "live_unavailable", "live notifications are unavailable", nil)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	writeEvent(w, flusher, "chat.sync", map[string]bool{"sync": true})
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	lifetime := time.NewTimer(5 * time.Minute)
	defer lifetime.Stop()
	controller := http.NewResponseController(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-lifetime.C:
			return
		case <-heartbeat.C:
			if !s.auth.IsActiveUser(actorID) {
				return
			}
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			writeEvent(w, flusher, "chat.ping", map[string]bool{"ping": true})
		case <-poll.C:
			pollCtx, pollCancel := context.WithTimeout(r.Context(), 2*time.Second)
			current, pollErr := s.socialService.ConversationSequences(pollCtx, actorID)
			pollCancel()
			if pollErr != nil {
				continue
			}
			for convID, seq := range current {
				if seq <= known[convID] {
					continue
				}
				known[convID] = seq
				payload, _ := json.Marshal(map[string]any{"conversationId": convID, "sequence": seq})
				_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
				writeEvent(w, flusher, "chat.changed", map[string]string{"notice": string(payload)})
			}
		}
	}
}
func (s *Server) teamRequests(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	team := socialID(r, "teamId")
	if r.Method == "GET" {
		status := r.URL.Query().Get("status")
		if status == "" {
			status = "pending"
		}
		page, size := socialPage(r)
		out, err := s.socialService.Requests(r.Context(), actor.ID, team, status, page, size)
		if err != nil {
			s.socialError(w, r, err)
			return
		}
		httpx.Write(w, r, 200, out)
		return
	}
	var in struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if decode(r, &in) != nil {
		s.socialError(w, r, social.ErrInvalid)
		return
	}
	if err := s.socialService.Decide(r.Context(), actor.ID, team, socialID(r, "requestId"), in.Decision, in.Reason); err != nil {
		s.socialError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]bool{"decided": true})
}
func (s *Server) teamInvitations(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	team := socialID(r, "teamId")
	if r.Method == "GET" {
		page, size := socialPage(r)
		out, err := s.socialService.Invitations(r.Context(), actor.ID, team, page, size)
		if err != nil {
			s.socialError(w, r, err)
			return
		}
		httpx.Write(w, r, 200, out)
		return
	}
	var in struct {
		ExpectedVersion int       `json:"expectedVersion"`
		MaxUses         int       `json:"maxUses"`
		ExpiresAt       time.Time `json:"expiresAt"`
		Enabled         bool      `json:"enabled"`
	}
	if decode(r, &in) != nil {
		s.socialError(w, r, social.ErrInvalid)
		return
	}
	id := socialID(r, "invitationId")
	if r.Method == "PATCH" && id == uuid.Nil {
		s.socialError(w, r, social.ErrInvalid)
		return
	}
	out, err := s.socialService.WriteInvitation(r.Context(), actor.ID, team, id, in.ExpectedVersion, in.MaxUses, in.ExpiresAt, in.Enabled)
	if err != nil {
		s.socialError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, out)
}
func (s *Server) teamInvitation(w http.ResponseWriter, r *http.Request) {
	if !s.socialReady(w, r) {
		return
	}
	id := socialID(r, "invitationId")
	if r.Method == "GET" {
		out, err := s.socialService.Invitation(r.Context(), id)
		if err != nil {
			s.socialError(w, r, err)
			return
		}
		httpx.Write(w, r, 200, out)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	team, err := s.socialService.AcceptInvitation(r.Context(), actor.ID, id)
	if err != nil {
		s.socialError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"teamId": team})
}
