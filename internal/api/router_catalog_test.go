package api

import (
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	contract "hsoj/api"
)

func TestRouterOpenAPICatalogParity(t *testing.T) {
	if err := contract.Validate(); err != nil {
		t.Fatal(err)
	}
	router, ok := (&Server{}).Router().(chi.Routes)
	if !ok {
		t.Fatal("Router does not expose chi routes")
	}
	registered := make(map[string]bool)
	if err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		registered[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	catalog := make(map[string]bool)
	for _, operation := range contract.Catalog() {
		catalog[operation.Method+" "+operation.Path] = true
	}
	for key := range registered {
		if !catalog[key] {
			t.Errorf("registered route missing from OpenAPI catalog: %s", key)
		}
	}
	for key := range catalog {
		if !registered[key] {
			t.Errorf("OpenAPI catalog entry has no registered route: %s", key)
		}
	}
}
