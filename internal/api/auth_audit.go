package api

import (
	"net/http"
	"net/netip"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/audit"
)

const (
	authFlowRegister       = "register"
	authFlowLogin          = "login"
	authFlowRefresh        = "refresh"
	authFlowEmailChange    = "email_change"
	authFlowPasswordChange = "password_change"
)

// auditClientIP trusts forwarded addresses only when the socket peer is a
// configured proxy. It deliberately remains separate from clientIP, whose
// existing CAPTCHA and proof behavior uses the immediate peer.
func (s *Server) auditClientIP(r *http.Request) string {
	peer, ok := remotePeerIP(r)
	if !ok {
		return ""
	}
	if !s.isTrustedProxy(peer) {
		return peer.String()
	}
	values := r.Header.Values("X-Forwarded-For")
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 4096 {
		return peer.String()
	}
	parts := strings.Split(values[0], ",")
	if len(parts) == 0 || len(parts) > 32 {
		return peer.String()
	}
	chain := make([]netip.Addr, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		addr, err := netip.ParseAddr(part)
		if err != nil || addr.Zone() != "" {
			return peer.String()
		}
		chain = append(chain, addr.Unmap())
	}
	current := peer
	for i := len(chain) - 1; i >= 0; i-- {
		if !s.isTrustedProxy(current) {
			return current.String()
		}
		current = chain[i]
	}
	return current.String()
}

func remotePeerIP(r *http.Request) (netip.Addr, bool) {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || peer.Addr().Zone() != "" {
		return netip.Addr{}, false
	}
	return peer.Addr().Unmap(), true
}

func (s *Server) isTrustedProxy(peer netip.Addr) bool {
	for _, raw := range s.cfg.AuthTrustedProxyCIDRs {
		prefix, err := netip.ParsePrefix(raw)
		if err == nil && prefix.Contains(peer.Unmap()) {
			return true
		}
	}
	return false
}

func (s *Server) recordMemoryAuthEvent(action string, actor uuid.UUID, ip, flow, rotation string) {
	if s.stateStore != nil {
		return
	}
	detail := map[string]any{"ip": ip, "flow": flow}
	if rotation != "" {
		detail["rotation"] = rotation
	}
	summary := "已签发访问令牌"
	if action == "register_success" {
		summary = "用户注册成功"
	} else if action == "login_success" {
		summary = "用户登录成功"
	} else if action == "login_failure" {
		summary = "用户登录失败"
	}
	targetType, targetID := "", ""
	if actor != uuid.Nil {
		targetType, targetID = "user", actor.String()
	}
	s.auditLog.Record(audit.SourceAuth, action, actor, targetType, targetID, summary, "", detail)
}
