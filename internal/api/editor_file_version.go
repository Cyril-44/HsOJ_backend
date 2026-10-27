package api

import (
	"net/http"
	"strconv"
	"strings"

	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

type editorVersionWriter struct {
	http.ResponseWriter
	receipt *storage.ProblemWriteReceipt
}

func (w *editorVersionWriter) WriteHeader(status int) {
	if w.receipt.Version > 0 {
		w.Header().Set("X-HsOJ-Revision", strconv.Itoa(w.receipt.Version))
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *editorVersionWriter) Write(p []byte) (int, error) {
	if w.receipt.Version > 0 {
		w.Header().Set("X-HsOJ-Revision", strconv.Itoa(w.receipt.Version))
	}
	return w.ResponseWriter.Write(p)
}
func (w *editorVersionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (s *Server) requireEditorVersion(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.Atoi(strings.Trim(r.Header.Get("If-Match"), `"`))
		if err != nil || version < 1 {
			httpx.Fail(w, r, 400, "invalid_input", "If-Match must name the current editor revision", nil)
			return
		}
		receipt := &storage.ProblemWriteReceipt{ExpectedRevision: version}
		next.ServeHTTP(&editorVersionWriter{w, receipt}, r.WithContext(storage.WithProblemWrite(r.Context(), receipt)))
	})
}
