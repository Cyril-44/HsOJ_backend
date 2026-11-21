package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	contract "hsoj/api"
)

func TestRequestOperationUsesMatchedCanonicalTemplate(t *testing.T) {
	want, ok := contract.Match(http.MethodGet, "/problems/{slug}/files")
	if !ok {
		t.Fatal("OpenAPI catalog must list problem file reads")
	}
	router := chi.NewRouter()
	var got contract.Operation
	var matched bool
	router.With(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, matched = requestOperation(r)
			next.ServeHTTP(w, r)
		})
	}).Get("/problems/{slug}/files", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/problems/actual-slug/files", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("status = %d", response.Code)
	}
	if !matched || got.OperationID != want.OperationID || got.Path != "/problems/{slug}/files" {
		t.Fatalf("matched operation = %+v, %v; want %+v", got, matched, want)
	}
}

func TestRequestOperationDoesNotInferFromURLPath(t *testing.T) {
	router := chi.NewRouter()
	var matched bool
	router.With(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, matched = requestOperation(r)
			next.ServeHTTP(w, r)
		})
	}).Get("/problems/{slug}/unlisted-files", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/problems/actual-slug/unlisted-files", nil))
	if matched {
		t.Fatal("route with no exact method/template catalog match inherited policy from concrete URL")
	}
}

func TestProtectRecaptchaFailsClosedForUncataloguedMatchedRoute(t *testing.T) {
	server := fixServer(t)
	router := chi.NewRouter()
	router.With(server.protectApiRecaptcha).Get("/unlisted/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/unlisted/value", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("uncatalogued route status = %d, want 503", response.Code)
	}
}
