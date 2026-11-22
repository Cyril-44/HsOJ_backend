package api

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/google/uuid"
	contract "hsoj/api"
	"hsoj/internal/audit"
	"hsoj/internal/platform/httpx"
)

type operationResponseWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *operationResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type operationAuditMetadata struct {
	Reason  string
	ActorID *uuid.UUID
}
type operationAuditMetadataKey struct{}

func setOperationAuditReason(r *http.Request, reason string) {
	if metadata, ok := r.Context().Value(operationAuditMetadataKey{}).(*operationAuditMetadata); ok {
		metadata.Reason = reason
	}
}

func setOperationAuditActor(r *http.Request, actor uuid.UUID) {
	if actor == uuid.Nil {
		return
	}
	if metadata, ok := r.Context().Value(operationAuditMetadataKey{}).(*operationAuditMetadata); ok {
		id := actor
		metadata.ActorID = &id
	}
}

func (w *operationResponseWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	w.wrote = true
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}
func (w *operationResponseWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

type operationResponseFlusher struct{ *operationResponseWriter }

func (w operationResponseFlusher) Flush() {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	w.ResponseWriter.(http.Flusher).Flush()
}

type operationResponseHijacker struct{ *operationResponseWriter }

func (w operationResponseHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.ResponseWriter.(http.Hijacker).Hijack()
}

type operationResponseStreamHijacker struct{ *operationResponseWriter }

func (w operationResponseStreamHijacker) Flush() {
	operationResponseFlusher{w.operationResponseWriter}.Flush()
}
func (w operationResponseStreamHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return operationResponseHijacker{w.operationResponseWriter}.Hijack()
}

func trackedResponseWriter(w http.ResponseWriter) (*operationResponseWriter, http.ResponseWriter) {
	tracked := &operationResponseWriter{ResponseWriter: w}
	_, flush := w.(http.Flusher)
	_, hijack := w.(http.Hijacker)
	switch {
	case flush && hijack:
		return tracked, operationResponseStreamHijacker{tracked}
	case flush:
		return tracked, operationResponseFlusher{tracked}
	case hijack:
		return tracked, operationResponseHijacker{tracked}
	default:
		return tracked, tracked
	}
}

// auditOperation is applied after chi has selected a route, so requestOperation
// sees the stable catalog operation ID and path template even when auth fails.
func (s *Server) auditOperation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op, ok := requestOperation(r)
		if !ok || s.stateStore == nil {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("X-Request-ID") == "" {
			r.Header.Set("X-Request-ID", uuid.NewString())
		}
		metadata := &operationAuditMetadata{}
		r = r.WithContext(context.WithValue(r.Context(), operationAuditMetadataKey{}, metadata))
		settings, err := audit.LoadSettings(r.Context(), s.stateStore.DB, operationDefaults())
		if err != nil || !settings.Enabled[op.OperationID] {
			next.ServeHTTP(w, r)
			return
		}
		rw, wrapped := trackedResponseWriter(w)
		next.ServeHTTP(wrapped, r)
		if !rw.wrote {
			rw.status = http.StatusOK
		}
		actorID := metadata.ActorID
		if actorID == nil {
			if actor, authenticated := s.auth.ContextUser(r.Context()); authenticated {
				id := actor.ID
				actorID = &id
			} else if token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); token != r.Header.Get("Authorization") {
				if id, err := s.auth.ParseAccess(token); err == nil {
					if _, ok := s.auth.UserByID(id); ok {
						actorID = &id
					}
				}
			}
		}
		detail := map[string]any{"method": strings.ToUpper(r.Method), "path": op.Path, "family": op.Family, "summary": op.OperationID, "outcome": operationOutcome(rw.status), "status": rw.status}
		if metadata.Reason != "" {
			detail["reason"] = metadata.Reason
		}
		if ip := s.auditClientIP(r); ip != "" {
			detail["ip"] = ip
		}
		statusCode, requestID := rw.status, rw.Header().Get("X-Request-ID")
		if requestID == "" {
			requestID = httpx.RequestID(r)
		}
		event := audit.RequestEvent{OperationID: op.OperationID, Type: op.Method + " " + op.Path, Detail: detail, ActorID: actorID, StatusCode: &statusCode, RequestID: &requestID}
		if err := audit.InsertRequestEvent(context.WithoutCancel(r.Context()), s.stateStore.DB, event); err != nil {
			slog.Error("request audit insert failed", "requestId", *event.RequestID, "operationId", event.OperationID, "error", err)
		}
	})
}

func operationOutcome(status int) string {
	switch {
	case status < 400:
		return "success"
	case status < 500:
		return "client_error"
	default:
		return "server_error"
	}
}

func operationDefaults() map[string]bool {
	out := map[string]bool{}
	for _, op := range contract.Catalog() {
		out[op.OperationID] = op.Method != http.MethodGet && op.Method != http.MethodHead && legacyAuditedFamily(op.Family)
	}
	return out
}

func legacyAuditedFamily(family string) bool {
	switch family {
	case "admin", "auth", "blogs", "contests", "discussions", "files", "pastes", "personal", "problem-sets", "problems", "site-pages", "teams", "users", "uploads":
		return true
	default:
		return false
	}
}
