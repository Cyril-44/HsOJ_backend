package api

import (
	"net/http"
	"net/netip"
	"strings"
)

// Cookie transport follows the browser's protocol, not the application mode.
// Only configured immediate peers may report a TLS-terminating proxy's scheme.
func (s *Server) secureRefreshCookie(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	proto := r.Header.Values("X-Forwarded-Proto")
	if len(proto) != 1 || !strings.EqualFold(strings.TrimSpace(proto[0]), "https") {
		return false
	}
	for _, raw := range s.cfg.AuthTrustedProxyCIDRs {
		prefix, err := netip.ParsePrefix(raw)
		if err == nil && prefix.Contains(peer.Addr().Unmap()) {
			return true
		}
	}
	return false
}
