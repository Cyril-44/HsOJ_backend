package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type readDeadlineRecorder struct {
	http.ResponseWriter
	deadline time.Time
}

func (w *readDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func TestWithUploadTimeoutUsesEffectiveParentDeadline(t *testing.T) {
	callerDeadline := time.Now().Add(time.Hour)
	ctx, cancel := context.WithDeadline(context.Background(), callerDeadline)
	defer cancel()
	request := httptest.NewRequest(http.MethodPost, "/upload", nil).WithContext(ctx)
	writer := &readDeadlineRecorder{ResponseWriter: httptest.NewRecorder()}
	var receivedDeadline time.Time
	withUploadTimeout(24*time.Hour)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		receivedDeadline, _ = r.Context().Deadline()
	})).ServeHTTP(writer, request)
	if !receivedDeadline.Equal(callerDeadline) {
		t.Fatalf("effective context deadline = %s, want caller deadline %s", receivedDeadline, callerDeadline)
	}
	if !writer.deadline.Equal(callerDeadline) {
		t.Fatalf("read deadline = %s, want caller deadline %s", writer.deadline, callerDeadline)
	}
}

func TestWithMultipartUploadTimeoutOnlyWrapsMultipart(t *testing.T) {
	middleware := withMultipartUploadTimeout(24 * time.Hour)
	for _, contentType := range []string{"application/json", "multipart/form-data; boundary=abc"} {
		t.Run(contentType, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/submissions", nil)
			request.Header.Set("Content-Type", contentType)
			writer := &readDeadlineRecorder{ResponseWriter: httptest.NewRecorder()}
			var gotDeadline bool
			middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, gotDeadline = r.Context().Deadline()
			})).ServeHTTP(writer, request)
			if want := contentType != "application/json"; gotDeadline != want {
				t.Fatalf("context has deadline = %v, want %v", gotDeadline, want)
			}
			if want := contentType != "application/json"; !writer.deadline.IsZero() != want {
				t.Fatalf("read deadline set = %v, want %v", !writer.deadline.IsZero(), want)
			}
		})
	}
}
