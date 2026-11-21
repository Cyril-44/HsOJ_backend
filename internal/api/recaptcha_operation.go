package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	contract "hsoj/api"
)

// requestOperation resolves CAPTCHA policy from the route Chi actually matched.
// URL paths are deliberately not used as fallbacks: an unregistered route is
// exempt only when its catalog entry explicitly has no CAPTCHA metadata.
func requestOperation(r *http.Request) (contract.Operation, bool) {
	route := chi.RouteContext(r.Context())
	if route == nil {
		return contract.Operation{}, false
	}
	template := route.RoutePattern()
	if template == "" {
		return contract.Operation{}, false
	}
	return contract.Match(r.Method, template)
}
