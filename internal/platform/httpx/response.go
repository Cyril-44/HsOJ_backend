package httpx

import (
	"encoding/json"
	"github.com/google/uuid"
	"net/http"
)

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}
type envelope struct {
	Data  any            `json:"data"`
	Meta  map[string]any `json:"meta"`
	Error *Error         `json:"error"`
}

func RequestID(r *http.Request) string {
	if id := r.Header.Get("X-Request-ID"); id != "" {
		return id
	}
	return uuid.NewString()
}
func Write(w http.ResponseWriter, r *http.Request, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", RequestID(r))
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(envelope{Data: data, Meta: map[string]any{"requestId": RequestID(r)}, Error: nil})
}
func Fail(w http.ResponseWriter, r *http.Request, status int, code, message string, details any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", RequestID(r))
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(envelope{Data: nil, Meta: map[string]any{"requestId": RequestID(r)}, Error: &Error{Code: code, Message: message, Details: details}})
}
