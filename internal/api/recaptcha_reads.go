package api

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"hsoj/internal/platform/httpx"
)

type readProof struct {
	Action string `json:"action"`
	IP     string `json:"ip"`
	Host   string `json:"host"`
	jwt.RegisteredClaims
}

func reusableReadAction(action string) bool {
	return action == "read" || action == "search" || action == "file_read"
}

func (s *Server) readProofKey() []byte {
	key := sha256.Sum256([]byte("hsoj:recaptcha:read-proof:" + s.cfg.JWTAccessSecret))
	return key[:]
}

func (s *Server) validReadProof(r *http.Request, action string) bool {
	u, ok := s.auth.ContextUser(r.Context())
	if !ok || r.Method != http.MethodGet || !reusableReadAction(action) {
		return false
	}
	claims := &readProof{}
	token, err := jwt.ParseWithClaims(r.Header.Get("X-Recaptcha-Proof"), claims, func(*jwt.Token) (any, error) { return s.readProofKey(), nil }, jwt.WithValidMethods([]string{"HS256"}), jwt.WithAudience("hsoj:recaptcha:read"), jwt.WithExpirationRequired())
	return err == nil && token.Valid && claims.Subject == u.ID.String() && claims.Action == action && claims.IP == clientIP(r) && claims.Host == strings.ToLower(r.Host)
}

// Exchange one single-use Google token for a 60-second, user/action/IP/host-bound
// read proof. Mutations and downloads always verify their own Google token.
func (s *Server) recaptchaReadProof(w http.ResponseWriter, r *http.Request) {
	action := chi.URLParam(r, "action")
	if !reusableReadAction(action) {
		httpx.Fail(w, r, 400, "invalid_input", "unsupported read action", nil)
		return
	}
	s.requireRecaptcha(action, true)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _ := s.auth.ContextUser(r.Context())
		claims := readProof{Action: action, IP: clientIP(r), Host: strings.ToLower(r.Host), RegisteredClaims: jwt.RegisteredClaims{Subject: u.ID.String(), Audience: jwt.ClaimStrings{"hsoj:recaptcha:read"}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))}}
		proof, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.readProofKey())
		if err != nil {
			httpx.Fail(w, r, 500, "internal_error", "cannot issue read proof", nil)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		httpx.Write(w, r, 200, map[string]any{"proof": proof, "expiresIn": 60})
	})).ServeHTTP(w, r)
}

// Route protection uses the same catalog published to all request transports.
// Category-dependent file gates retain the asset exemption after authorization.
func (s *Server) protectApiRecaptcha(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		operation, ok := requestOperation(r)
		route := chi.RouteContext(r.Context())
		if route != nil && route.RoutePattern() != "" && !ok {
			httpx.Fail(w, r, http.StatusServiceUnavailable, "recaptcha_policy_unavailable", "request operation is missing from the verification catalog", nil)
			return
		}
		if ok && operation.Captcha != nil && operation.Captcha.Availability != "conditional" {
			s.requireRecaptcha(operation.Captcha.Action, operation.Captcha.Version == 3)(next).ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
