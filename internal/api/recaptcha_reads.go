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

func readRecaptchaPolicy(path string) string {
	p := strings.Split(strings.Trim(path, "/"), "/")
	if len(p) == 7 && p[0] == "submissions" && p[2] == "revisions" && p[4] == "cases" && p[6] == "previews" {
		return "file_read"
	}
	if len(p) == 6 && p[0] == "problems" && p[2] == "testdata" && p[3] == "files" && p[5] == "preview" {
		return "file_read"
	}
	if len(p) >= 2 && p[0] == "admin" && p[1] == "users" {
		return "search"
	}
	business := p[0] == "problems" || p[0] == "posts" || p[0] == "discussions" || p[0] == "contests" || p[0] == "teams" || p[0] == "domains" || p[0] == "users"
	last := p[len(p)-1]
	if (len(p) == 1 && (business || last == "tags" || last == "problem-banks")) || last == "search" || last == "members" || last == "users" || last == "comments" || last == "posts" || last == "files" {
		return "search"
	}
	if business && len(p) > 1 && last != "me" && last != "scoreboard" {
		return "read"
	}
	return ""
}

func (s *Server) protectBusinessReads(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if action := readRecaptchaPolicy(r.URL.Path); action != "" {
				s.requireRecaptcha(action, true)(next).ServeHTTP(w, r)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
