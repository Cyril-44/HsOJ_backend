package api

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	contract "hsoj/api"
	"hsoj/internal/auth"
	"hsoj/internal/platform/config"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/recaptcha"
)

type readProof struct {
	Action string `json:"action"`
	IP     string `json:"ip"`
	Host   string `json:"host"`
	jwt.RegisteredClaims
}

// recaptchaVerifier owns a reused HTTP client for Google siteverify calls and
// per-IP failure throttling. Config values (enabled, keys, verify URL, hostnames)
// are read dynamically from Server.cfg so test overrides work without rebuilding.
type recaptchaVerifier struct {
	mu       sync.Mutex
	proxyRaw string
	proxySet bool
	proxyErr error
	client   *http.Client
	failed   map[string][]time.Time
}

func newRecaptchaVerifier() *recaptchaVerifier {
	return &recaptchaVerifier{failed: map[string][]time.Time{}}
}

func (v *recaptchaVerifier) httpClient(cfg config.Config) (*http.Client, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.proxySet && v.proxyRaw == cfg.RecaptchaProxy {
		return v.client, v.proxyErr
	}
	proxyURL, proxyErr := cfg.RecaptchaProxyURL()
	v.proxyRaw = cfg.RecaptchaProxy
	v.proxySet = true
	v.proxyErr = proxyErr
	if proxyErr != nil {
		v.client = nil
		return nil, proxyErr
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// An empty proxy explicitly means direct, independent of HTTP(S)_PROXY.
	transport.Proxy = nil
	if proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	v.client = &http.Client{Transport: transport, Timeout: 5 * time.Second}
	return v.client, nil
}

func (v *recaptchaVerifier) failureLimited(ip string) bool {
	now := time.Now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	failures := v.failed[ip][:0]
	for _, at := range v.failed[ip] {
		if now.Sub(at) < time.Minute {
			failures = append(failures, at)
		}
	}
	v.failed[ip] = failures
	return len(failures) >= 10
}

func (v *recaptchaVerifier) recordFailure(ip string) {
	now := time.Now().UTC()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.failed[ip] = append(v.failed[ip], now)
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
	token, err := jwt.ParseWithClaims(
		r.Header.Get("X-Recaptcha-Proof"),
		claims,
		func(*jwt.Token) (any, error) { return s.readProofKey(), nil },
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithAudience("hsoj:recaptcha:read"),
		jwt.WithExpirationRequired(),
	)
	return err == nil && token.Valid &&
		claims.Subject == u.ID.String() &&
		claims.Action == action &&
		claims.IP == clientIP(r) &&
		claims.Host == strings.ToLower(r.Host)
}

// requestOperation resolves CAPTCHA policy from the route Chi actually matched.
// URL paths are deliberately not used as fallbacks.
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

// recaptchaMiddleware is the single route-level verification gate for every
// routed endpoint. It resolves policy strictly from the matched OpenAPI
// operation and delegates actual verification to verifyRecaptcha.
func (s *Server) recaptchaMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		operation, matched := requestOperation(r)
		route := chi.RouteContext(r.Context())
		if route != nil && route.RoutePattern() != "" && !matched {
			httpx.Fail(w, r, http.StatusServiceUnavailable, "recaptcha_policy_unavailable", "request operation is missing from the verification catalog", nil)
			return
		}
		if !matched || operation.Captcha == nil || !s.cfg.RecaptchaEnabled {
			next.ServeHTTP(w, r)
			return
		}
		if s.recaptcha != nil {
			revision, err := s.recaptcha.Current(r.Context())
			if err != nil {
				httpx.Fail(w, r, http.StatusServiceUnavailable, "database_error", "cannot read verification policy", nil)
				return
			}
			if !revision.Enabled[operation.OperationID] {
				next.ServeHTTP(w, r)
				return
			}
		}
		if !s.verifyRecaptcha(w, r, operation.Captcha.Action, operation.Captcha.Version == 3) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// verifyRecaptcha is the single implementation of reCAPTCHA proof/token
// verification, shared by recaptchaMiddleware and recaptchaReadProof.
func (s *Server) verifyRecaptcha(w http.ResponseWriter, r *http.Request, action string, v3 bool) bool {
	secret := s.cfg.RecaptchaSecret(v3)
	client, proxyErr := s.captchaVerifier.httpClient(s.cfg)
	if secret == "" || proxyErr != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "recaptcha_unconfigured", "reCAPTCHA is enabled but not configured", nil)
		return false
	}
	if v3 && reusableReadAction(action) && r.Method == http.MethodGet && r.Header.Get("X-Recaptcha-Proof") != "" {
		if s.validReadProof(r, action) {
			return true
		}
		httpx.Fail(w, r, http.StatusForbidden, "recaptcha_failed", "read proof is invalid or expired", nil)
		return false
	}
	ip := clientIP(r)
	if s.captchaVerifier.failureLimited(ip) {
		httpx.Fail(w, r, http.StatusTooManyRequests, "rate_limited", "too many reCAPTCHA failures; retry later", nil)
		return false
	}
	token := r.Header.Get("X-Recaptcha-Token")
	if token == "" {
		s.captchaVerifier.recordFailure(ip)
		httpx.Fail(w, r, http.StatusForbidden, "recaptcha_required", "reCAPTCHA token is required", nil)
		return false
	}
	form := url.Values{"secret": {secret}, "response": {token}}
	if ip != "" {
		form.Set("remoteip", ip)
	}
	// 站点到 Google 的出网偶发抖动（超时/连接重置）不应把整个操作判成
	// 503：同一 token 静默重试一次（siteverify 是幂等只读校验）。
	var response *http.Response
	for attempt := 0; ; attempt++ {
		request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.cfg.RecaptchaVerifyURL, strings.NewReader(form.Encode()))
		if err != nil {
			httpx.Fail(w, r, http.StatusServiceUnavailable, "recaptcha_unavailable", "reCAPTCHA verification is unavailable", nil)
			return false
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, err = client.Do(request)
		if err == nil {
			break
		}
		if attempt == 0 && r.Context().Err() == nil {
			slog.Warn("recaptcha verify transport error; retrying",
				"requestId", httpx.RequestID(r), "action", action, "error", err)
			continue
		}
		slog.Warn("recaptcha verify unreachable",
			"requestId", httpx.RequestID(r), "action", action, "error", err)
		httpx.Fail(w, r, http.StatusServiceUnavailable, "recaptcha_unavailable", "reCAPTCHA verification is unavailable", nil)
		return false
	}
	defer response.Body.Close()
	var result struct {
		Success  bool    `json:"success"`
		Action   string  `json:"action,omitempty"`
		Score    float64 `json:"score,omitempty"`
		Hostname string  `json:"hostname,omitempty"`
	}
	if response.StatusCode/100 != 2 || json.NewDecoder(response.Body).Decode(&result) != nil || !result.Success {
		s.captchaVerifier.recordFailure(ip)
		providerHost, hostErr := config.NormalizeRecaptchaHostname(result.Hostname)
		if hostErr != nil {
			providerHost = ""
		}
		slog.Warn("recaptcha verify rejected by provider",
			"requestId", httpx.RequestID(r), "action", action, "v3", v3,
			"host", providerHost, "requestHost", r.Host, "status", response.StatusCode)
		httpx.Fail(w, r, http.StatusForbidden, "recaptcha_failed", "reCAPTCHA verification failed", nil)
		return false
	}
	requestHost := strings.ToLower(hostOnly(r.Host))
	responseHost, hostnameMatches := s.recaptchaHostnameMatch(result.Hostname, r.Host)
	if !hostnameMatches {
		s.captchaVerifier.recordFailure(ip)
		slog.Warn("recaptcha hostname mismatch",
			"requestId", httpx.RequestID(r), "action", action,
			"tokenHost", responseHost, "requestHost", requestHost)
		httpx.Fail(w, r, http.StatusForbidden, "recaptcha_failed", "reCAPTCHA hostname did not match", nil)
		return false
	}
	if v3 && (result.Action != action || result.Score < s.cfg.RecaptchaV3MinScore) {
		s.captchaVerifier.recordFailure(ip)
		slog.Warn("recaptcha action or score below threshold",
			"requestId", httpx.RequestID(r), "action", action, "tokenAction", result.Action,
			"score", result.Score, "threshold", s.cfg.RecaptchaV3MinScore, "host", responseHost)
		httpx.Fail(w, r, http.StatusForbidden, "recaptcha_failed", "reCAPTCHA action or score did not match", nil)
		return false
	}
	slog.Info("recaptcha verified",
		"requestId", httpx.RequestID(r), "action", action, "score", result.Score, "host", responseHost)
	if err := s.auth.RecordCaptchaVerification(r.Context(), auth.CaptchaVerification{
		Action: result.Action, Score: result.Score, Hostname: result.Hostname,
	}); err != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "database_error", "cannot record verification", nil)
		return false
	}
	return true
}

// Exchange one single-use Google token for a 60-second, user/action/IP/host-bound
// read proof. Mutations and downloads always verify their own Google token.
func (s *Server) recaptchaReadProof(w http.ResponseWriter, r *http.Request) {
	action := chi.URLParam(r, "action")
	if !reusableReadAction(action) {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "unsupported read action", nil)
		return
	}
	if s.cfg.RecaptchaEnabled && !s.verifyRecaptcha(w, r, action, true) {
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	claims := readProof{
		Action: action,
		IP:     clientIP(r),
		Host:   strings.ToLower(r.Host),
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   u.ID.String(),
			Audience:  jwt.ClaimStrings{"hsoj:recaptcha:read"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
		},
	}
	proof, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.readProofKey())
	if err != nil {
		httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "cannot issue read proof", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.Write(w, r, http.StatusOK, map[string]any{"proof": proof, "expiresIn": 60})
}

func (s *Server) recaptchaPolicy(w http.ResponseWriter, r *http.Request) {
	revision, err := s.recaptcha.Current(r.Context())
	if err != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "database_error", "cannot read verification policy", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var visible any = revision
	if r.URL.Path == "/auth/recaptcha-policy" {
		visible = map[string]any{"revisionNo": revision.RevisionNo, "enabled": revision.Enabled}
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"revision": visible, "catalog": contract.Catalog(), "deploymentEnabled": s.cfg.RecaptchaEnabled})
}

func (s *Server) updateRecaptcha(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Enabled        map[string]*bool `json:"enabled"`
		BaseRevisionNo *int             `json:"baseRevisionNo"`
		Reason         string           `json:"reason"`
	}
	if decode(r, &input) != nil || input.BaseRevisionNo == nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "baseRevisionNo, reason and valid operation selections are required", nil)
		return
	}
	enabled := map[string]bool{}
	for key, value := range input.Enabled {
		if value == nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "operation selections must be booleans", nil)
			return
		}
		enabled[key] = *value
	}
	actor, _ := s.auth.ContextUser(r.Context())
	revision, err := s.recaptcha.Update(r.Context(), actor.ID, enabled, *input.BaseRevisionNo, input.Reason)
	switch {
	case errors.Is(err, recaptcha.ErrConflict):
		httpx.Fail(w, r, http.StatusConflict, "revision_conflict", err.Error(), nil)
	case errors.Is(err, recaptcha.ErrInvalid):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", err.Error(), nil)
	case err != nil:
		httpx.Fail(w, r, http.StatusInternalServerError, "database_error", "cannot write verification policy", nil)
	default:
		httpx.Write(w, r, http.StatusOK, revision)
	}
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func hostOnly(host string) string {
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		return parsedHost
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	return host
}

// recaptchaHostnameMatch checks Google's browser hostname against an exact
// configured set when present. With no configured set, it falls back to the
// canonical hostname in the API request authority. Origin and forwarded-host
// headers are deliberately not consulted.
func (s *Server) recaptchaHostnameMatch(providerHostname, requestHost string) (string, bool) {
	providerHostname, err := config.NormalizeRecaptchaHostname(providerHostname)
	if err != nil {
		return "", false
	}
	if len(s.cfg.RecaptchaAllowedHostnames) == 0 {
		requestHostname, err := config.NormalizeRecaptchaHostname(hostOnly(requestHost))
		return providerHostname, err == nil && requestHostname == providerHostname
	}
	for _, allowed := range s.cfg.RecaptchaAllowedHostnames {
		allowed, err := config.NormalizeRecaptchaHostname(allowed)
		if err == nil && allowed == providerHostname {
			return providerHostname, true
		}
	}
	return providerHostname, false
}
