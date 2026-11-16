package api

import (
	"context"
	"mime"
	"net/http"
	"time"
)

// withUploadTimeout gives an upload one shared budget for receiving the body,
// waiting for a destination save slot, fetching URLs and persisting files.
// The request's existing context remains the parent so caller cancellation and
// server shutdown are still observed.
func withUploadTimeout(timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			deadline, _ := ctx.Deadline()
			controller := http.NewResponseController(w)
			// This is best-effort: in-memory/test writers and some server wrappers
			// do not expose connection read deadlines. Context cancellation still
			// bounds all downstream work in those cases.
			_ = controller.SetReadDeadline(deadline)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// withMultipartUploadTimeout gives multipart submissions the upload budget,
// while ordinary JSON code submissions retain their normal request lifetime.
func withMultipartUploadTimeout(timeout time.Duration) func(http.Handler) http.Handler {
	upload := withUploadTimeout(timeout)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if mediaType == "multipart/form-data" {
				upload(next).ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
