package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"strings"
	"sync"
	"time"
)

var ErrUnauthorized = errors.New("unauthorized")

type User struct {
	ID              uuid.UUID `json:"id"`
	Email           string    `json:"email"`
	DisplayName     string    `json:"displayName"`
	PreferredLocale string    `json:"preferredLocale"`
}
type Service struct {
	mu    sync.RWMutex
	users map[string]struct {
		user User
		hash []byte
	}
	accessSecret, refreshSecret string
	accessTTL, refreshTTL       time.Duration
	refresh                     map[string]uuid.UUID
}

func New(as, rs string, at, rt time.Duration) *Service {
	return &Service{users: map[string]struct {
		user User
		hash []byte
	}{}, refresh: map[string]uuid.UUID{}, accessSecret: as, refreshSecret: rs, accessTTL: at, refreshTTL: rt}
}
func (s *Service) Register(email, password, name string) (User, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	email = strings.ToLower(strings.TrimSpace(email))
	if _, ok := s.users[email]; ok {
		return User{}, "", errors.New("email already exists")
	}
	h, e := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if e != nil {
		return User{}, "", e
	}
	u := User{ID: uuid.New(), Email: email, DisplayName: name, PreferredLocale: "zh-CN"}
	s.users[email] = struct {
		user User
		hash []byte
	}{u, h}
	return u, s.token(u, s.accessSecret, s.accessTTL, "access"), nil
}
func (s *Service) Login(email, password string) (User, string, error) {
	s.mu.RLock()
	x, ok := s.users[strings.ToLower(strings.TrimSpace(email))]
	s.mu.RUnlock()
	if !ok || bcrypt.CompareHashAndPassword(x.hash, []byte(password)) != nil {
		return User{}, "", ErrUnauthorized
	}
	return x.user, s.token(x.user, s.accessSecret, s.accessTTL, "access"), nil
}
func (s *Service) token(u User, secret string, ttl time.Duration, typ string) string {
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": u.ID.String(), "email": u.Email, "typ": typ, "exp": time.Now().Add(ttl).Unix(), "iat": time.Now().Unix()})
	v, _ := t.SignedString([]byte(secret))
	return v
}
func (s *Service) Refresh(u User) string { return s.token(u, s.accessSecret, s.accessTTL, "access") }
func (s *Service) NewRefreshToken(u User) string {
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": u.ID.String(), "email": u.Email, "typ": "refresh", "jti": uuid.NewString(), "exp": time.Now().Add(s.refreshTTL).Unix(), "iat": time.Now().Unix()})
	token, _ := t.SignedString([]byte(s.refreshSecret))
	sum := sha256.Sum256([]byte(token))
	s.mu.Lock()
	s.refresh[hex.EncodeToString(sum[:])] = u.ID
	s.mu.Unlock()
	return token
}
func (s *Service) RotateRefreshToken(token string) (User, string, error) {
	t, err := jwt.Parse(token, func(t *jwt.Token) (any, error) { return []byte(s.refreshSecret), nil })
	if err != nil || !t.Valid {
		return User{}, "", ErrUnauthorized
	}
	claims, ok := t.Claims.(jwt.MapClaims)
	if !ok {
		return User{}, "", ErrUnauthorized
	}
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	s.mu.Lock()
	id, exists := s.refresh[key]
	delete(s.refresh, key)
	s.mu.Unlock()
	if !exists || claims["sub"] != id.String() {
		return User{}, "", ErrUnauthorized
	}
	u, ok := s.UserByID(id)
	if !ok {
		return User{}, "", ErrUnauthorized
	}
	return u, s.NewRefreshToken(u), nil
}
func (s *Service) ParseAccess(token string) (uuid.UUID, error) {
	t, e := jwt.Parse(token, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != "HS256" {
			return nil, ErrUnauthorized
		}
		return []byte(s.accessSecret), nil
	})
	if e != nil || !t.Valid {
		return uuid.Nil, ErrUnauthorized
	}
	claims, ok := t.Claims.(jwt.MapClaims)
	if !ok {
		return uuid.Nil, ErrUnauthorized
	}
	sub, ok := claims["sub"].(string)
	if !ok {
		return uuid.Nil, ErrUnauthorized
	}
	id, e := uuid.Parse(sub)
	return id, e
}
func (s *Service) UserByID(id uuid.UUID) (User, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, x := range s.users {
		if x.user.ID == id {
			return x.user, true
		}
	}
	return User{}, false
}
func (s *Service) ContextUser(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userKey{}).(User)
	return u, ok
}

type userKey struct{}

func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}
