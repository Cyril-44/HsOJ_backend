package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	contract "hsoj/api"
	"hsoj/internal/platform/config"
	"hsoj/internal/recaptcha"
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

func TestRecaptchaMiddlewareFailsClosedForUncataloguedMatchedRoute(t *testing.T) {
	server := fixServer(t)
	router := chi.NewRouter()
	router.With(server.recaptchaMiddleware).Get("/unlisted/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/unlisted/value", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("uncatalogued route status = %d, want 503", response.Code)
	}
}

func TestEveryRoutedOperationMatchesCatalogAndNoWebSocketRoute(t *testing.T) {
	server := fixServer(t)
	routes, ok := server.Router().(chi.Routes)
	if !ok {
		t.Fatal("Router() must implement chi.Routes")
	}
	routed := map[string]bool{}
	err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if route == "/ws" {
			t.Fatalf("removed /ws route is still mounted")
		}
		op, matched := contract.Match(method, route)
		if !matched {
			t.Errorf("routed operation %s %s missing from OpenAPI catalog", method, route)
			return nil
		}
		routed[op.Method+" "+op.Path] = true
		if !contract.IsSystemRecaptchaExempt(method, route) && op.Captcha == nil {
			t.Errorf("routed operation %s %s has nil captcha policy", method, route)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range contract.Catalog() {
		key := op.Method + " " + op.Path
		if !routed[key] {
			t.Errorf("catalog operation %s is not mounted in Router()", key)
		}
	}
}

func TestRouterEnforcesToggledPublicAndAuthenticatedOperations(t *testing.T) {
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success":  true,
			"hostname": "example.com",
			"score":    0.9,
			"action":   r.Form.Get("response"),
		})
	}))
	defer verifier.Close()
	s := New(config.Config{
		JWTAccessSecret: "a", JWTRefreshSecret: "r",
		AccessTokenTTL: time.Hour, RefreshTokenTTL: time.Hour,
		RecaptchaEnabled: true, RecaptchaV2SecretKey: "v2", RecaptchaV3SecretKey: "v3",
		RecaptchaVerifyURL: verifier.URL, RecaptchaV3MinScore: 0.5,
	})
	_, token := fixUser(t, s, "toggle-ops@example.com")

	// Enable a public GET route (/auth/capabilities) and an authenticated GET route (/auth/me)
	// that default to disabled; verify the single router middleware enforces both.
	flags := recaptcha.Defaults()
	capOp, ok := contract.Match(http.MethodGet, "/auth/capabilities")
	if !ok {
		t.Fatal("missing /auth/capabilities")
	}
	meOp, ok := contract.Match(http.MethodGet, "/auth/me")
	if !ok {
		t.Fatal("missing /auth/me")
	}
	flags[capOp.OperationID] = true
	flags[meOp.OperationID] = true
	current, _ := s.recaptcha.Current(context.Background())
	if _, err := s.recaptcha.Update(context.Background(), uuid.New(), flags, current.RevisionNo, "enable public and me reads"); err != nil {
		t.Fatal(err)
	}

	router := s.Router()
	send := func(method, path, bearer, captcha string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if captcha != "" {
			r.Header.Set("X-Recaptcha-Token", captcha)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	// Unauthenticated public GET rejects without token and passes with direct V3 token.
	if w := send(http.MethodGet, "/auth/capabilities", "", ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "recaptcha_required") {
		t.Fatalf("enabled public route without token: %d %s", w.Code, w.Body.String())
	}
	if w := send(http.MethodGet, "/auth/capabilities", "", "read"); w.Code != http.StatusOK {
		t.Fatalf("enabled public route with token: %d %s", w.Code, w.Body.String())
	}

	// Authenticated GET checks auth before CAPTCHA, then enforces CAPTCHA.
	if w := send(http.MethodGet, "/auth/me", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /auth/me should fail 401 before captcha: %d", w.Code)
	}
	if w := send(http.MethodGet, "/auth/me", token, ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "recaptcha_required") {
		t.Fatalf("enabled /auth/me without token: %d %s", w.Code, w.Body.String())
	}
	if w := send(http.MethodGet, "/auth/me", token, "read"); w.Code != http.StatusOK {
		t.Fatalf("enabled /auth/me with token: %d %s", w.Code, w.Body.String())
	}

	// System-reserved /healthz and /auth/recaptcha-policy stay exempt.
	for _, path := range []string{"/healthz", "/auth/recaptcha-policy"} {
		if w := send(http.MethodGet, path, "", ""); w.Code != http.StatusOK {
			t.Fatalf("system-reserved %s failed: %d %s", path, w.Code, w.Body.String())
		}
	}
	// Removed /ws returns 404.
	if w := send(http.MethodGet, "/ws", token, "read"); w.Code != http.StatusNotFound {
		t.Fatalf("removed /ws status = %d, want 404", w.Code)
	}
}
