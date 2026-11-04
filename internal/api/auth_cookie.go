package api

import (
	"net/http"
	"strings"
)

// Cookie transport follows the browser's protocol, not the application mode.
// Only configured immediate peers may report a TLS-terminating proxy's scheme.
func (s *Server) secureRefreshCookie(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	peer, ok := remotePeerIP(r)
	if !ok {
		return false
	}
	proto := r.Header.Values("X-Forwarded-Proto")
	if len(proto) != 1 || !strings.EqualFold(strings.TrimSpace(proto[0]), "https") {
		return false
	}
	return s.isTrustedProxy(peer)
}
