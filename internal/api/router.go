package api

import (
	"encoding/json"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/auth"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/platform/httpx"
	ws "hsoj/internal/platform/websocket"
	"net/http"
	"strings"
	"time"
)

type Server struct {
	cfg   config.Config
	auth  *auth.Service
	hub   *ws.Hub
	redis *redis.Client
}

func New(cfg config.Config) *Server {
	var client *redis.Client
	if cfg.RedisURL != "" {
		client = redis.NewClient(&redis.Options{Addr: cfg.RedisURL})
	}
	return &Server{cfg: cfg, auth: auth.New(cfg.JWTAccessSecret, cfg.JWTRefreshSecret, cfg.AccessTokenTTL, cfg.RefreshTokenTTL), hub: ws.New(cfg.WebSocketAllowedOrigins), redis: client}
}
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.Write(w, r, http.StatusOK, map[string]any{"status": "ok", "time": time.Now()})
	})
	r.Route("/api/v1", func(r chi.Router) {
		r.Post("/auth/register", s.register)
		r.Post("/auth/login", s.login)
		r.Post("/auth/logout", func(w http.ResponseWriter, r *http.Request) {
			httpx.Write(w, r, 200, map[string]any{"loggedOut": true})
		})
		r.Post("/auth/refresh", s.refresh)
		r.Get("/i18n/locales", s.locales)
		r.Get("/i18n/translations", s.translations)
		r.Get("/ws", s.hub.ServeHTTP)
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Get("/me", s.me)
			r.Patch("/me/preferences", s.preferences)
			r.Get("/problems", s.problems)
			r.Post("/problems", s.createProblem)
			r.Get("/problems/{slug}", s.problem)
			r.Get("/workspaces", s.workspaces)
			r.Get("/files/{id}/download-url", s.downloadURL)
			r.Get("/submissions", s.submissions)
			r.Post("/submissions", s.createSubmission)
		})
	})
	return r
}
func decode(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var x struct{ Email, Password, DisplayName string }
	if decode(r, &x) != nil || x.Email == "" || len(x.Password) < 8 {
		httpx.Fail(w, r, 400, "invalid_input", "email and password are required", nil)
		return
	}
	u, t, e := s.auth.Register(x.Email, x.Password, x.DisplayName)
	if e != nil {
		httpx.Fail(w, r, 409, "email_exists", e.Error(), nil)
		return
	}
	s.setRefreshCookie(w, u)
	httpx.Write(w, r, 201, map[string]any{"user": u, "accessToken": t})
}
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var x struct{ Email, Password string }
	if decode(r, &x) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid request", nil)
		return
	}
	u, t, e := s.auth.Login(x.Email, x.Password)
	if e != nil {
		httpx.Fail(w, r, 401, "unauthorized", "invalid credentials", nil)
		return
	}
	s.setRefreshCookie(w, u)
	httpx.Write(w, r, 200, map[string]any{"user": u, "accessToken": t})
}
func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("refresh_token")
	if err != nil {
		httpx.Fail(w, r, 401, "unauthorized", "refresh token required", nil)
		return
	}
	u, token, err := s.auth.RotateRefreshToken(c.Value)
	if err != nil {
		httpx.Fail(w, r, 401, "unauthorized", "refresh token invalid or replayed", nil)
		return
	}
	s.setRefreshCookie(w, u)
	httpx.Write(w, r, 200, map[string]any{"user": u, "accessToken": s.auth.Refresh(u), "refreshTokenRotated": token != ""})
}
func (s *Server) setRefreshCookie(w http.ResponseWriter, u auth.User) {
	http.SetCookie(w, &http.Cookie{Name: "refresh_token", Value: s.auth.NewRefreshToken(u), Path: "/api/v1/auth", HttpOnly: true, Secure: s.cfg.AppEnv == "production", SameSite: http.SameSiteLaxMode, MaxAge: int(s.cfg.RefreshTokenTTL.Seconds())})
}
func (s *Server) locales(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, 200, []map[string]any{{"code": "zh-CN", "name": "简体中文", "isDefault": true}, {"code": "en-US", "name": "English", "isDefault": false}})
}
func (s *Server) translations(w http.ResponseWriter, r *http.Request) {
	locale := r.URL.Query().Get("locale")
	if locale == "" {
		locale = "zh-CN"
	}
	httpx.Write(w, r, 200, map[string]any{"locale": locale, "namespace": "ui", "translations": map[string]string{"app.name": "HsOJ", "common.submit": "提交"}})
}
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		id, e := s.auth.ParseAccess(p)
		if e != nil {
			httpx.Fail(w, r, 401, "unauthorized", "authentication required", nil)
			return
		}
		u, ok := s.auth.UserByID(id)
		if !ok {
			httpx.Fail(w, r, 401, "unauthorized", "user not found", nil)
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
	})
}
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	httpx.Write(w, r, 200, u)
}
func (s *Server) preferences(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var x struct {
		PreferredLocale string `json:"preferredLocale"`
	}
	if decode(r, &x) != nil || x.PreferredLocale == "" {
		httpx.Fail(w, r, 400, "invalid_input", "preferredLocale is required", nil)
		return
	}
	u.PreferredLocale = x.PreferredLocale
	httpx.Write(w, r, 200, u)
}
func (s *Server) problems(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, 200, map[string]any{"items": []any{}, "nextCursor": nil})
}
func (s *Server) createProblem(w http.ResponseWriter, r *http.Request) {
	var x map[string]any
	if decode(r, &x) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid problem", nil)
		return
	}
	x["id"] = time.Now().UnixNano()
	httpx.Write(w, r, 201, x)
}
func (s *Server) problem(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, 200, map[string]any{
		"slug": chi.URLParam(r, "slug"), "content_locale": r.URL.Query().Get("locale"),
		"available_locales": []string{"zh-CN", "en-US"}, "components": []any{},
	})
}
func (s *Server) workspaces(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	httpx.Write(w, r, 200, map[string]any{"items": []any{map[string]any{"type": "personal", "ownerId": u.ID}}})
}
func (s *Server) downloadURL(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, 200, map[string]any{"fileId": chi.URLParam(r, "id"), "url": "", "expiresIn": 0})
}
func (s *Server) submissions(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, 200, map[string]any{"items": []any{}, "nextCursor": nil})
}
func (s *Server) createSubmission(w http.ResponseWriter, r *http.Request) {
	var x struct {
		Job    *judge.Job     `json:"job"`
		Fields map[string]any `json:"fields"`
	}
	if decode(r, &x) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid submission", nil)
		return
	}
	if x.Job != nil {
		if _, err := judge.PublishJob(r.Context(), s.redis, s.cfg.JudgeJobsStream, *x.Job); err != nil {
			httpx.Fail(w, r, 422, "invalid_judge_job", err.Error(), nil)
			return
		}
	}
	data := map[string]any{"id": time.Now().UnixNano(), "verdict": "Queued"}
	if x.Fields != nil {
		data["fields"] = x.Fields
	}
	s.hub.Publish(ws.Event{Type: "submission.queued", Data: data})
	httpx.Write(w, r, 202, data)
}
