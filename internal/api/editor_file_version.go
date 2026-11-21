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

func setEditorRevisionHeaders(header http.Header, receipt *storage.ProblemWriteReceipt) {
	if receipt == nil {
		return
	}
	if receipt.Version > 0 {
		header.Set("X-HsOJ-Revision", strconv.Itoa(receipt.Version))
	}
	if receipt.BaseVersion > 0 {
		header.Set("X-HsOJ-Base-Revision", strconv.Itoa(receipt.BaseVersion))
	}
}

func (w *editorVersionWriter) WriteHeader(status int) {
	setEditorRevisionHeaders(w.Header(), w.receipt)
	w.ResponseWriter.WriteHeader(status)
}
func (w *editorVersionWriter) Write(p []byte) (int, error) {
	setEditorRevisionHeaders(w.Header(), w.receipt)
	return w.ResponseWriter.Write(p)
}
func (w *editorVersionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (s *Server) requireEditorVersion(next http.Handler) http.Handler {
	return s.requireEditorVersionMode(next, false)
}

func (s *Server) requireUploadEditorVersion(next http.Handler) http.Handler {
	return s.requireEditorVersionMode(next, true)
}

func (s *Server) requireEditorVersionMode(next http.Handler, allowRebase bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.Atoi(strings.Trim(r.Header.Get("If-Match"), `"`))
		if err != nil || version < 1 {
			httpx.Fail(w, r, 400, "invalid_input", "If-Match must name the current testdata section version", nil)
			return
		}
		receipt := &storage.ProblemWriteReceipt{ExpectedRevision: version, AllowRebase: allowRebase}
		next.ServeHTTP(&editorVersionWriter{w, receipt}, r.WithContext(storage.WithProblemWrite(r.Context(), receipt)))
	})
}
