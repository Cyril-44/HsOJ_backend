package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
)

type uploadProgress struct {
	Phase      string `json:"phase"`
	FileIndex  int    `json:"fileIndex,omitempty"`
	FileCount  int    `json:"fileCount,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`
	TotalBytes int64  `json:"totalBytes,omitempty"`
}

func uploadProgressID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	values, present := r.URL.Query()["uploadId"]
	if !present {
		return uuid.Nil, false
	}
	if len(values) != 1 {
		httpx.Fail(w, r, 400, "invalid_input", "invalid uploadId", nil)
		return uuid.Nil, false
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" {
		httpx.Fail(w, r, 400, "invalid_input", "invalid uploadId", nil)
		return uuid.Nil, false
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid uploadId", nil)
		return uuid.Nil, false
	}
	return id, true
}

func (s *Server) publishUploadProgress(ctx context.Context, actorID, uploadID uuid.UUID, p uploadProgress) {
	if s.redis == nil || uploadID == uuid.Nil {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	b, err := json.Marshal(p)
	if err == nil {
		_ = s.redis.Publish(bounded, fmt.Sprintf("hsoj:upload:%s:%s", actorID, uploadID), string(b)).Err()
	}
}

func (s *Server) uploadEvents(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.auth.ContextUser(r.Context())
	if !ok {
		httpx.Fail(w, r, http.StatusUnauthorized, "unauthorized", "login required", nil)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "uploadId"))
	if err != nil || id == uuid.Nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid upload id", nil)
		return
	}
	if s.redis == nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "live_unavailable", "upload progress is unavailable", nil)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		httpx.Fail(w, r, http.StatusInternalServerError, "stream_unavailable", "streaming is unavailable", nil)
		return
	}
	channel := fmt.Sprintf("hsoj:upload:%s:%s", actor.ID, id)
	sub := s.redis.Subscribe(r.Context(), channel)
	defer sub.Close()
	ready, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	_, err = sub.Receive(ready)
	cancel()
	if err != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "live_unavailable", "upload progress is unavailable", nil)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
	writeEvent(w, flusher, "stream.open", map[string]any{})
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	lifetime := time.NewTimer(10 * time.Minute)
	defer lifetime.Stop()
	messages := sub.Channel()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-lifetime.C:
			return
		case <-heartbeat.C:
			if !s.auth.IsActiveUser(actor.ID) {
				return
			}
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			writeEvent(w, flusher, "stream.ping", map[string]any{})
		case msg, open := <-messages:
			if !open {
				return
			}
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			_, _ = fmt.Fprintf(w, "event: upload.progress\ndata: %s\n\n", msg.Payload)
			flusher.Flush()
		}
	}
}
