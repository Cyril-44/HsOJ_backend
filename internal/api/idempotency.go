package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

const maxIdempotentRequestBody = 2 * 1024 * 1024

type idempotencyEntry struct {
	fingerprint string
	status      int
	header      http.Header
	body        []byte
	expiresAt   time.Time
}

type idempotencyCache struct {
	mu      sync.Mutex
	entries map[string]idempotencyEntry
}

func newIdempotencyCache() *idempotencyCache {
	return &idempotencyCache{entries: map[string]idempotencyEntry{}}
}

func (s *Server) withIdempotency(next http.Handler) http.Handler {
	return s.withIdempotencyLimit(maxIdempotentRequestBody)(next)
}

func (s *Server) withIdempotencyLimit(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("Idempotency-Key")
			if key == "" {
				next.ServeHTTP(w, r)
				return
			}
			if len(key) < 1 || len(key) > 255 {
				httpx.Fail(w, r, http.StatusPreconditionFailed, "invalid_idempotency_key", "Idempotency-Key must contain 1 to 255 characters", nil)
				return
			}
			user, _ := s.auth.ContextUser(r.Context())
			actor := user.ID.String()
			if user.ID == uuid.Nil {
				actor = "anonymous:" + clientIP(r)
			}
			probeLimit := min(limit, maxIdempotentRequestBody)
			if probeLimit < 0 {
				probeLimit = 0
			}
			head, err := io.ReadAll(io.LimitReader(r.Body, probeLimit+1))
			if err != nil || int64(len(head)) > limit {
				_ = r.Body.Close()
				httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "idempotent request body exceeds the limit", nil)
				return
			}
			var fingerprint string
			if int64(len(head)) <= maxIdempotentRequestBody {
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(head))
				fingerprint = idempotencyFingerprint(actor, r.Method, r.URL.RequestURI(), head)
			} else {
				tmp, tmpErr := os.CreateTemp("", "hsoj-idemp-*")
				if tmpErr != nil {
					_ = r.Body.Close()
					httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "unable to stage idempotent request body", nil)
					return
				}
				defer os.Remove(tmp.Name())
				defer tmp.Close()

				sum := newIdempotencyHasher(actor, r.Method, r.URL.RequestURI())
				if _, wErr := io.MultiWriter(tmp, sum).Write(head); wErr != nil {
					_ = r.Body.Close()
					httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "unable to stage idempotent request body", nil)
					return
				}
				remaining := limit - int64(len(head))
				copied, copyErr := io.Copy(io.MultiWriter(tmp, sum), io.LimitReader(r.Body, remaining+1))
				_ = r.Body.Close()
				if copyErr != nil || copied > remaining {
					httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "idempotent request body exceeds the limit", nil)
					return
				}
				if _, seekErr := tmp.Seek(0, io.SeekStart); seekErr != nil {
					httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "unable to stage idempotent request body", nil)
					return
				}
				r.Body = tmp
				fingerprint = hex.EncodeToString(sum.Sum(nil))
			}

			s.idempotency.mu.Lock()
			s.idempotency.pruneIdempotencyLocked(time.Now().UTC())
			if existing, ok := s.idempotency.entries[key]; ok {
				s.idempotency.mu.Unlock()
				if existing.fingerprint != fingerprint {
					httpx.Fail(w, r, http.StatusConflict, "idempotency_key_reused", "Idempotency-Key was already used for a different request", nil)
					return
				}
				if existing.status == 0 {
					httpx.Fail(w, r, http.StatusConflict, "idempotency_in_progress", "request with the same Idempotency-Key is still running", nil)
					return
				}
				for name, values := range existing.header {
					for _, value := range values {
						w.Header().Add(name, value)
					}
				}
				w.Header().Set("X-Idempotent-Replay", "true")
				w.WriteHeader(existing.status)
				_, _ = w.Write(existing.body)
				return
			}
			s.idempotency.entries[key] = idempotencyEntry{fingerprint: fingerprint, expiresAt: time.Now().UTC().Add(10 * time.Minute)}
			s.idempotency.mu.Unlock()

			recorder := &idempotencyResponseWriter{header: http.Header{}}
			next.ServeHTTP(recorder, r)
			// Problem upload revision middleware wraps this recorder and updates its
			// receipt after storage commits. Copy that receipt into the cached response
			// while keeping If-Match validation ahead of idempotency replay.
			setEditorRevisionHeaders(recorder.header, storage.ProblemWriteReceiptFromContext(r.Context()))
			now := time.Now().UTC()
			s.idempotency.mu.Lock()
			if recorder.status >= 200 && recorder.status < 500 {
				s.idempotency.entries[key] = idempotencyEntry{
					fingerprint: fingerprint, status: recorder.status, header: recorder.header.Clone(),
					body: recorder.body.Bytes(), expiresAt: now.Add(10 * time.Minute),
				}
			} else {
				delete(s.idempotency.entries, key)
			}
			s.idempotency.mu.Unlock()
			for name, values := range recorder.header {
				for _, value := range values {
					w.Header().Add(name, value)
				}
			}
			w.WriteHeader(recorder.status)
			_, _ = w.Write(recorder.body.Bytes())
		})
	}
}

func (c *idempotencyCache) pruneIdempotencyLocked(now time.Time) {
	for key, entry := range c.entries {
		if entry.expiresAt.Before(now) {
			delete(c.entries, key)
		}
	}
}

func newIdempotencyHasher(actor, method, path string) hash.Hash {
	sum := sha256.New()
	_, _ = sum.Write([]byte(actor))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(method))
	_, _ = sum.Write([]byte{0})
	_, _ = sum.Write([]byte(path))
	_, _ = sum.Write([]byte{0})
	return sum
}

func idempotencyFingerprint(actor string, method, path string, body []byte) string {
	sum := newIdempotencyHasher(actor, method, path)
	_, _ = sum.Write(body)
	return hex.EncodeToString(sum.Sum(nil))
}

type idempotencyResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *idempotencyResponseWriter) Header() http.Header { return w.header }
func (w *idempotencyResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *idempotencyResponseWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(body)
}
