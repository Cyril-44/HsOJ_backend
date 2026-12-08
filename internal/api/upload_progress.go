package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	Bytes      *int64 `json:"bytes,omitempty"`
	TotalBytes *int64 `json:"totalBytes,omitempty"`
}

func (s *Server) acquireUploadDestination(w http.ResponseWriter, r *http.Request, actorID, uploadID uuid.UUID, key string, progress bool) (func(), error) {
	release, err := s.uploadQueue.acquire(r.Context(), key, func() {
		if progress {
			s.publishUploadProgress(r.Context(), actorID, uploadID, uploadProgress{Phase: "queued"})
		}
	})
	if err != nil {
		w.Header().Set("Retry-After", "1")
		httpx.Fail(w, r, http.StatusServiceUnavailable, "upload_queue_canceled", "upload stopped while waiting for its destination", nil)
		return nil, err
	}
	return release, nil
}

func progressInt(value int64) *int64 { return &value }

func (s *Server) acquireUploadIngress(w http.ResponseWriter, r *http.Request) (func(), bool) {
	release, ok := s.uploadQueue.acquireIngress()
	if !ok {
		w.Header().Set("Retry-After", "1")
		httpx.Fail(w, r, http.StatusServiceUnavailable, "upload_capacity_full", "upload service is at capacity; retry after an upload completes", nil)
		return nil, false
	}
	return release, true
}

// receivingBody measures bytes read from the inbound HTTP body (including
// multipart framing and metadata). Progress is coalesced so a fast or highly
// fragmented client cannot turn each underlying read into a Redis publish.
type receivingBody struct {
	io.ReadCloser
	read     int64
	lastSent int64
	lastAt   time.Time
	sentData bool
	finished bool
	total    int64
	emit     func(int64, int64)
}

func (b *receivingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read += int64(n)
	if b.emit != nil && b.read != b.lastSent && (!b.sentData || time.Since(b.lastAt) >= 250*time.Millisecond) {
		b.emit(b.read, b.total)
		b.lastSent, b.lastAt, b.sentData = b.read, time.Now(), true
	}
	if errors.Is(err, io.EOF) {
		b.finish()
	}
	return n, err
}

func (b *receivingBody) finish() {
	if b.emit != nil && !b.finished {
		b.emit(b.read, b.total)
		b.lastSent, b.finished = b.read, true
	}
}

func (s *Server) trackUploadReceiving(r *http.Request, actorID, uploadID uuid.UUID) *receivingBody {
	if s.redis == nil || uploadID == uuid.Nil {
		return nil
	}
	// Contest-batch ingress installs this wrapper outside idempotency so its
	// counters include the actual network body read. Reuse it in the parser
	// instead of wrapping twice (which would double-count and emit duplicate
	// progress events).
	if body, ok := r.Body.(*receivingBody); ok {
		return body
	}
	total := int64(0)
	if r.ContentLength > 0 {
		total = r.ContentLength
	}
	body := &receivingBody{ReadCloser: r.Body, total: total, lastAt: time.Now()}
	body.emit = func(read, total int64) {
		p := uploadProgress{Phase: "receiving", Bytes: progressInt(read)}
		if total > 0 {
			p.TotalBytes = progressInt(total)
		}
		s.publishUploadProgress(r.Context(), actorID, uploadID, p)
	}
	initial := uploadProgress{Phase: "receiving", Bytes: progressInt(0)}
	if total > 0 {
		initial.TotalBytes = progressInt(total)
	}
	s.publishUploadProgress(r.Context(), actorID, uploadID, initial)
	r.Body = body
	return body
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

func (s *Server) importDownloadObserver(r *http.Request, actorID, uploadID uuid.UUID, progress bool, fileIndex, fileCount int) func(int64, int64) {
	if !progress {
		return nil
	}
	return func(bytes, total int64) {
		p := uploadProgress{Phase: "downloading", FileIndex: fileIndex, FileCount: fileCount, Bytes: progressInt(bytes)}
		if total > 0 {
			p.TotalBytes = progressInt(total)
		}
		s.publishUploadProgress(r.Context(), actorID, uploadID, p)
	}
}

func (s *Server) publishUploadPhase(r *http.Request, actorID, uploadID uuid.UUID, progress bool, phase string, fileIndex, fileCount int, bytes, totalBytes int64) {
	if !progress {
		return
	}
	p := uploadProgress{Phase: phase, FileIndex: fileIndex, FileCount: fileCount}
	if bytes >= 0 {
		p.Bytes = progressInt(bytes)
	}
	if totalBytes > 0 {
		p.TotalBytes = progressInt(totalBytes)
	}
	s.publishUploadProgress(r.Context(), actorID, uploadID, p)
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
	lifetime := time.NewTimer(uploadTimeout)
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
