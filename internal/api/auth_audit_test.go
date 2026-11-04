package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hsoj/internal/platform/config"
)

func TestAuditClientIPTrustsOnlyConfiguredProxyChain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		peer  string
		trust []string
		xff   []string
		want  string
	}{
		{name: "direct peer ignores spoofed forwarding", peer: "198.51.100.12:4321", xff: []string{"203.0.113.9"}, want: "198.51.100.12"},
		{name: "trusted proxy uses rightmost client", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8"}, xff: []string{"192.0.2.99, 203.0.113.9"}, want: "203.0.113.9"},
		{name: "walks trusted proxy hops from right", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8", "10.0.0.0/8"}, xff: []string{"198.51.100.10, 10.1.2.3"}, want: "198.51.100.10"},
		{name: "canonical ipv6 client", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8"}, xff: []string{"2001:0db8:0:0::1"}, want: "2001:db8::1"},
		{name: "trusted ipv6 proxy and mapped client", peer: "[2001:db8::2]:443", trust: []string{"2001:db8::/64"}, xff: []string{"::ffff:203.0.113.5"}, want: "203.0.113.5"},
		{name: "mapped ipv4 peer is canonical", peer: "[::ffff:192.0.2.7]:1234", xff: []string{"203.0.113.1"}, want: "192.0.2.7"},
		{name: "missing header falls back to proxy", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8"}, want: "127.0.0.1"},
		{name: "malformed chain falls back to proxy", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8"}, xff: []string{"203.0.113.1, not-an-ip"}, want: "127.0.0.1"},
		{name: "empty chain item falls back to proxy", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8"}, xff: []string{"203.0.113.1, "}, want: "127.0.0.1"},
		{name: "duplicate headers fall back to proxy", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8"}, xff: []string{"198.51.100.1", "203.0.113.1"}, want: "127.0.0.1"},
		{name: "zone address falls back to proxy", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8"}, xff: []string{"fe80::1%eth0"}, want: "127.0.0.1"},
		{name: "too many valid hops fall back to proxy", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8"}, xff: []string{strings.TrimSuffix(strings.Repeat("198.51.100.1,", 32)+"203.0.113.1", ",")}, want: "127.0.0.1"},
		{name: "oversized header falls back to proxy", peer: "127.0.0.1:443", trust: []string{"127.0.0.0/8"}, xff: []string{strings.Repeat("198.51.100.1,", 400)}, want: "127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: config.Config{AuthTrustedProxyCIDRs: tc.trust}}
			r := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
			r.RemoteAddr = tc.peer
			for _, value := range tc.xff {
				r.Header.Add("X-Forwarded-For", value)
			}
			if got := s.auditClientIP(r); got != tc.want {
				t.Fatalf("auditClientIP() = %q, want %q", got, tc.want)
			}
		})
	}
}
