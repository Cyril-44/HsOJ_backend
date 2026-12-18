package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"hsoj/internal/platform/assetref"
	"net/mail"
	"sync"
)

var ErrUnauthorized = errors.New("unauthorized")
var ErrForbidden = errors.New("forbidden")
var ErrEmailExists = errors.New("email already exists")
var ErrInvalidProfile = errors.New("invalid profile")

type User struct {
	ID              uuid.UUID `json:"id"`
	Email           string    `json:"email"`
	DisplayName     string    `json:"displayName"`
	PreferredLocale string    `json:"preferredLocale"`
	Role            string    `json:"role"`
	Tags            []string  `json:"tags"`
	IsActive        bool      `json:"isActive"`
	IsSiteOwner     bool      `json:"isSiteOwner"`
	DefaultCodeOpen bool      `json:"defaultCodeOpen"`
}
type PublicProfile struct {
	UserID      uuid.UUID `json:"userId"`
	DisplayName string    `json:"displayName"`
	Bio         string    `json:"bio"`
	Signature   string    `json:"signature"`
	AvatarURL   string    `json:"avatarUrl"`
	Role        string    `json:"role,omitempty"`
	Tags        []string  `json:"tags"`
	UpdatedAt   time.Time `json:"updatedAt"`
}
type ProfileRevision struct {
	ID         uuid.UUID     `json:"id"`
	RevisionNo int           `json:"revisionNo"`
	Profile    PublicProfile `json:"profile"`
	ChangedBy  uuid.UUID     `json:"changedBy"`
	Reason     string        `json:"reason,omitempty"`
	CreatedAt  time.Time     `json:"createdAt"`
}
type ProfileInput struct {
	DisplayName *string `json:"displayName"`
	Bio         *string `json:"bio"`
	Signature   *string `json:"signature"`
	AvatarURL   *string `json:"avatarUrl"`
	Reason      string  `json:"reason,omitempty"`
}
type PreferencesInput struct {
	PreferredLocale *string `json:"preferredLocale"`
	DefaultCodeOpen *bool   `json:"defaultCodeOpen"`
	Reason          string  `json:"reason,omitempty"`
}
type Preferences struct {
	PreferredLocale string `json:"preferredLocale"`
	DefaultCodeOpen bool   `json:"defaultCodeOpen"`
}
type PreferencesRevision struct {
	ID          uuid.UUID   `json:"id"`
	RevisionNo  int         `json:"revisionNo"`
	Preferences Preferences `json:"preferences"`
	ChangedBy   uuid.UUID   `json:"changedBy"`
	Reason      string      `json:"reason,omitempty"`
	CreatedAt   time.Time   `json:"createdAt"`
}
type CaptchaVerification struct {
	Action     string    `json:"action"`
	Score      float64   `json:"score,omitempty"`
	Hostname   string    `json:"hostname,omitempty"`
	VerifiedAt time.Time `json:"verifiedAt"`
}
type account struct {
	user                User
	hash                []byte
	profile             PublicProfile
	revisions           []ProfileRevision
	preferenceRevisions []PreferencesRevision
}
type Service struct {
	db                          *sql.DB
	mu                          sync.RWMutex
	users                       map[string]*account
	accessSecret, refreshSecret string
	accessTTL, refreshTTL       time.Duration
	refresh                     map[string]uuid.UUID
	rotated                     map[string]rotatedToken
	captchaVerifications        []CaptchaVerification
	loginSettings               LoginSettingsRevision
}

func New(as, rs string, at, rt time.Duration) *Service {
	if rt <= 0 {
		rt = 30 * 24 * time.Hour
	}
	// Login persistence is configured in whole days.
	rt = time.Duration((rt+24*time.Hour-1)/(24*time.Hour)) * 24 * time.Hour
	return &Service{users: map[string]*account{}, refresh: map[string]uuid.UUID{}, rotated: map[string]rotatedToken{}, accessSecret: as, refreshSecret: rs, accessTTL: at, refreshTTL: rt}
}

func (s *Service) RecordCaptchaVerification(ctx context.Context, verification CaptchaVerification) error {
	if s.db != nil {
		return s.sqlCaptcha(ctx, verification)
	}
	verification.VerifiedAt = time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.captchaVerifications = append(s.captchaVerifications, verification)
	return nil
}
func (s *Service) Register(email, password, name string) (User, string, error) {
	if s.db != nil {
		return s.sqlRegister(email, password, name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLoginSettingsLocked()
	if !s.loginSettings.RegistrationEnabled {
		return User{}, "", ErrRegistrationClosed
	}
	email, err := normalizeEmail(email)
	if err != nil {
		return User{}, "", err
	}
	if _, ok := s.users[email]; ok {
		return User{}, "", ErrEmailExists
	}
	if err := validatePassword(password); err != nil {
		return User{}, "", err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return User{}, "", err
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 128 {
		return User{}, "", ErrInvalidProfile
	}
	role := "user"
	if len(s.users) == 0 {
		// Bootstrap: the first registered user owns the site (admin) so a
		// fresh deployment is operable without manual SQL.
		role = "admin"
	}
	u := User{ID: uuid.New(), Email: email, DisplayName: name, PreferredLocale: "zh-CN", Role: role, Tags: []string{}, IsActive: true, IsSiteOwner: role == "admin"}
	p := PublicProfile{UserID: u.ID, DisplayName: name, Role: role, Tags: []string{}, UpdatedAt: time.Now().UTC()}
	now := time.Now().UTC()
	s.users[email] = &account{user: u, hash: h, profile: p, revisions: []ProfileRevision{{
		ID: uuid.New(), RevisionNo: 1, Profile: p, ChangedBy: u.ID, Reason: "register",
		CreatedAt: p.UpdatedAt,
	}}, preferenceRevisions: []PreferencesRevision{{
		ID: uuid.New(), RevisionNo: 1, Preferences: Preferences{PreferredLocale: u.PreferredLocale, DefaultCodeOpen: u.DefaultCodeOpen},
		ChangedBy: u.ID, Reason: "register", CreatedAt: now,
	}}}
	return u, s.token(u, s.accessSecret, s.accessTTL, "access"), nil
}
func (s *Service) Login(email, password string) (User, string, error) {
	if s.db != nil {
		return s.sqlLogin(email, password)
	}
	s.mu.RLock()
	x, ok := s.users[strings.ToLower(strings.TrimSpace(email))]
	if !ok || !x.user.IsActive || bcrypt.CompareHashAndPassword(x.hash, []byte(password)) != nil {
		s.mu.RUnlock()
		return User{}, "", ErrUnauthorized
	}
	u := x.user
	s.mu.RUnlock()
	return u, s.token(u, s.accessSecret, s.accessTTL, "access"), nil
}
func (s *Service) token(u User, secret string, ttl time.Duration, typ string) string {
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": u.ID.String(), "email": u.Email, "typ": typ, "exp": time.Now().Add(ttl).Unix(), "iat": time.Now().Unix()})
	v, _ := t.SignedString([]byte(secret))
	return v
}
func (s *Service) Refresh(u User) string { return s.token(u, s.accessSecret, s.accessTTL, "access") }
func (s *Service) NewRefreshToken(u User) string {
	if s.db != nil {
		return s.sqlNewSession(u)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newRefreshTokenLocked(u)
}

func (s *Service) newRefreshTokenLocked(u User) string {
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": u.ID.String(), "email": u.Email, "typ": "refresh", "jti": uuid.NewString(), "exp": time.Now().Add(s.refreshTTL).Unix(), "iat": time.Now().Unix()})
	token, _ := t.SignedString([]byte(s.refreshSecret))
	sum := sha256.Sum256([]byte(token))
	s.refresh[hex.EncodeToString(sum[:])] = u.ID
	return token
}

// rotateGrace lets a just-rotated refresh token be replayed once more within
// a short window.  Cookie rotation is single-use, so a lost HTTP response
// (backend restart mid-flight, network hiccup, two tabs racing past the
// localStorage lock) used to strand the session: the browser still holds the
// OLD cookie, the map no longer knows it, and the next refresh is rejected
// as a replay — logging the user out.  Within the grace window the SAME
// replacement token is returned, making rotation idempotent for retries.
const rotateGrace = 30 * time.Second

type rotatedToken struct {
	user    uuid.UUID
	next    string // the already-minted replacement refresh token
	expires time.Time
}

func (s *Service) RotateRefreshToken(token string) (User, string, error) {
	u, next, _, _, err := s.RotateRefreshTokenWithStatus(token)
	return u, next, err
}

func (s *Service) RotateRefreshTokenWithStatus(token string) (User, string, string, time.Duration, error) {
	if s.db != nil {
		return s.sqlRotateWithStatus(context.Background(), token, nil)
	}
	t, err := jwt.Parse(token, func(t *jwt.Token) (any, error) { return []byte(s.refreshSecret), nil }, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil || !t.Valid {
		return User{}, "", "", 0, ErrUnauthorized
	}
	claims, ok := t.Claims.(jwt.MapClaims)
	if !ok {
		return User{}, "", "", 0, ErrUnauthorized
	}
	if typ, _ := claims["typ"].(string); typ != "refresh" {
		return User{}, "", "", 0, ErrUnauthorized
	}
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	id, exists := s.refresh[key]
	if !exists {
		grace, replayed := s.rotated[key]
		if !replayed || !time.Now().UTC().Before(grace.expires) {
			return User{}, "", "", 0, ErrUnauthorized
		}
		if claims["sub"] != grace.user.String() {
			return User{}, "", "", 0, ErrUnauthorized
		}
		acc := s.accountByIDLocked(grace.user)
		if acc == nil || !acc.user.IsActive {
			return User{}, "", "", 0, ErrUnauthorized
		}
		return acc.user, grace.next, "grace_replay", s.refreshTTL, nil
	}
	if claims["sub"] != id.String() {
		return User{}, "", "", 0, ErrUnauthorized
	}
	acc := s.accountByIDLocked(id)
	if acc == nil || !acc.user.IsActive {
		return User{}, "", "", 0, ErrUnauthorized
	}
	delete(s.refresh, key)
	next := s.newRefreshTokenLocked(acc.user)
	s.rotated[key] = rotatedToken{user: id, next: next, expires: time.Now().UTC().Add(rotateGrace)}
	return acc.user, next, "rotated", s.refreshTTL, nil
}

// RevokeRefreshToken also invalidates a replacement issued during rotation,
// so logout cannot be undone by replaying the grace-window token.
func (s *Service) RevokeRefreshToken(token string) {
	if s.db != nil {
		s.sqlRevoke(token)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for token != "" {
		sum := sha256.Sum256([]byte(token))
		key := hex.EncodeToString(sum[:])
		delete(s.refresh, key)
		next := s.rotated[key].next
		delete(s.rotated, key)
		token = next
	}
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
	if typ, _ := claims["typ"].(string); typ != "access" {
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
	if s.db != nil {
		return s.sqlUser(id)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, x := range s.users {
		if x.user.ID == id {
			return x.user, true
		}
	}
	return User{}, false
}

// AdminUser is one directory row for the admin console.
type AdminUser struct {
	ID        uuid.UUID `json:"id"`
	Email     string    `json:"email"`
	Username  string    `json:"displayName"`
	Role      string    `json:"role"`
	Tags      []string  `json:"tags"`
	IsActive  bool      `json:"isActive"`
	CreatedAt time.Time `json:"createdAt"`
}

// ListAdminUsers returns the user directory (optionally filtered), sorted
// by registration time ascending.
func (s *Service) ListAdminUsers(query, role string, active *bool) []AdminUser {
	if s.db != nil {
		rows, _ := s.sqlAdminUsers(query, role, active, 1, 2147483647)
		return rows
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	needle := strings.ToLower(strings.TrimSpace(query))
	out := make([]AdminUser, 0, len(s.users))
	for _, x := range s.users {
		if needle != "" && !strings.Contains(strings.ToLower(x.user.Email), needle) &&
			!strings.Contains(strings.ToLower(x.user.DisplayName), needle) {
			continue
		}
		if role != "" && x.user.Role != role {
			continue
		}
		if active != nil && x.user.IsActive != *active {
			continue
		}
		out = append(out, AdminUser{
			ID: x.user.ID, Email: x.user.Email, Username: x.user.DisplayName,
			Role: x.user.Role, Tags: cloneTags(x.user.Tags), IsActive: x.user.IsActive, CreatedAt: x.profile.UpdatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// ListAdminUsersPage 过滤后在 offset 分页窗口内返回（1 起 page）；
// total 为过滤后总数。排序与 ListAdminUsers 一致（注册时间升序）。
func (s *Service) ListAdminUsersPage(query, role string, active *bool, page, pageSize int) ([]AdminUser, int) {
	if s.db != nil {
		return s.sqlAdminUsers(query, role, active, page, pageSize)
	}
	all := s.ListAdminUsers(query, role, active)
	total := len(all)
	start := (page - 1) * pageSize
	if start >= total {
		return []AdminUser{}, total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	return all[start:end], total
}

// SetActive suspends or re-activates an account.  Suspending revokes all
// refresh sessions immediately.
func (s *Service) SetActive(id uuid.UUID, active bool) error {
	if s.db != nil {
		_, err := s.sqlMutateAccount(id, func(x *account, tx *sql.Tx) error {
			x.user.IsActive = active
			if !active {
				return revokeUserSessions(tx, id)
			}
			return nil
		})
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.accountByIDLocked(id)
	if x == nil {
		return ErrUnauthorized
	}
	x.user.IsActive = active
	if !active {
		s.revokeRefreshLocked(id)
	}
	return nil
}

func (s *Service) SetRole(id uuid.UUID, role string) error {
	if s.db != nil {
		if role != "user" && role != "moderator" && role != "admin" {
			return ErrInvalidProfile
		}
		_, err := s.sqlMutateAccount(id, func(x *account, _ *sql.Tx) error { x.user.Role = role; return nil })
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if role != "user" && role != "moderator" && role != "admin" {
		return ErrInvalidProfile
	}
	x := s.accountByIDLocked(id)
	if x == nil {
		return ErrUnauthorized
	}
	x.user.Role = role
	return nil
}
func (s *Service) IsSiteOwner(id uuid.UUID) bool {
	u, ok := s.UserByID(id)
	return ok && u.IsSiteOwner && u.IsActive && u.Role == "admin"
}

func (s *Service) IsAdmin(id uuid.UUID) bool {
	if s.db != nil {
		u, ok := s.sqlUser(id)
		return ok && u.IsActive && u.Role == "admin"
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	x := s.accountByIDLocked(id)
	return x != nil && x.user.IsActive && x.user.Role == "admin"
}

// IsActiveUser reports whether the account exists and is usable; the domain
// permission evaluator treats missing accounts as a hard deny.
func (s *Service) IsActiveUser(id uuid.UUID) bool {
	u, ok := s.UserByID(id)
	return ok && u.IsActive
}

// Role returns the current account role for authorization projections.
func (s *Service) Role(id uuid.UUID) string {
	user, ok := s.UserByID(id)
	if !ok {
		return ""
	}
	return user.Role
}

// SearchUserIDsByName returns the IDs of every user whose display name
// contains the needle case-insensitively (submission-list user search).
func (s *Service) SearchUserIDsByName(needle string) []uuid.UUID {
	if s.db != nil {
		needle = strings.ToLower(strings.TrimSpace(needle))
		if needle == "" {
			return nil
		}
		rows, err := s.db.Query(`SELECT id FROM auth.users WHERE strpos(lower(display_name),$1)>0`, needle)
		if err != nil {
			panic(err)
		}
		defer rows.Close()
		out := []uuid.UUID{}
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				panic(err)
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			panic(err)
		}
		return out
	}
	needle = strings.ToLower(strings.TrimSpace(needle))
	if needle == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]uuid.UUID, 0)
	for _, account := range s.users {
		if strings.Contains(strings.ToLower(account.user.DisplayName), needle) {
			ids = append(ids, account.user.ID)
		}
	}
	return ids
}

// DisplayName resolves a display name for scoreboard rendering.
func (s *Service) DisplayName(id uuid.UUID) string {
	u, ok := s.UserByID(id)
	if !ok {
		return ""
	}
	return u.DisplayName
}

// UserTags returns a copy of a user's display tags.
func (s *Service) UserTags(id uuid.UUID) []string {
	u, ok := s.UserByID(id)
	if !ok {
		return []string{}
	}
	return cloneTags(u.Tags)
}

// UserBadges returns display name, site role, and display tags for rendering
// user badges behind author names across discussions, blogs, and comments.
func (s *Service) UserBadges(id uuid.UUID) (string, string, []string) {
	u, ok := s.UserByID(id)
	if !ok {
		return "", "", []string{}
	}
	return u.DisplayName, u.Role, cloneTags(u.Tags)
}

// Email resolves the account email (admin listing / search join keys).
func (s *Service) Email(id uuid.UUID) string {
	u, ok := s.UserByID(id)
	if !ok {
		return ""
	}
	return u.Email
}

// PublicUserSummary is one read-only directory entry: minimal public fields,
// never an email address or preference data.
type PublicUserSummary struct {
	ID          uuid.UUID `json:"id"`
	DisplayName string    `json:"displayName"`
	Signature   string    `json:"signature,omitempty"`
	Role        string    `json:"role,omitempty"`
	Tags        []string  `json:"tags"`
	IsActive    bool      `json:"isActive"`
	CreatedAt   time.Time `json:"createdAt,omitempty"`
}

// PublicUserPage is one cursor page of the directory; NextCursor is empty on
// the final page.
type PublicUserPage struct {
	Items      []PublicUserSummary `json:"items"`
	NextCursor string              `json:"nextCursor,omitempty"`
	// Total 是过滤后的总条数（前端分页展示用；与 cursor 分页并存）。
	Total int `json:"total"`
}

// UserSearchHit is one global user-search result for permission pickers.
// Email is set only when the hit came from the exact-email rule — the
// searcher already knew it — so display-name matches never leak addresses.
type UserSearchHit struct {
	ID          uuid.UUID `json:"id"`
	DisplayName string    `json:"displayName"`
	Signature   string    `json:"signature,omitempty"`
	Role        string    `json:"role,omitempty"`
	Tags        []string  `json:"tags"`
	Email       string    `json:"email,omitempty"`
}

// SearchUsers is the site-wide lookup behind permission-grant dialogs
// (domain admins, team managers, contest inviters).  Matching rules keep
// the directory unenumerable: display-name matching is a plain substring;
// email participates only as an exact match against the whole query, so a
// query containing "@" confirms at most the users whose address you
// already hold.  Ordering: exact-email hits first, then display-name
// prefix hits, then substring hits — each by registration time desc.
func (s *Service) SearchUsers(q string, limit int) []UserSearchHit {
	if s.db != nil {
		return s.sqlSearchUsers(q, limit)
	}
	needle := strings.TrimSpace(q)
	if needle == "" {
		return []UserSearchHit{}
	}
	emails := strings.Contains(needle, "@")
	look := strings.ToLower(needle)
	type ranked struct {
		hit      UserSearchHit
		rank     int
		joinedAt time.Time
	}
	joined := func(x *account) time.Time {
		if len(x.revisions) > 0 {
			return x.revisions[0].CreatedAt
		}
		return x.profile.UpdatedAt
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	found := make([]ranked, 0, limit)
	for _, x := range s.users {
		emailMatch := emails && strings.EqualFold(x.user.Email, needle)
		name := strings.ToLower(x.profile.DisplayName)
		rank := 0
		switch {
		case emailMatch:
			rank = 0
		case strings.HasPrefix(name, look):
			rank = 1
		case strings.Contains(name, look):
			rank = 2
		default:
			continue
		}
		hit := UserSearchHit{
			ID: x.user.ID, DisplayName: x.profile.DisplayName,
			Signature: x.profile.Signature, Role: x.user.Role, Tags: cloneTags(x.user.Tags),
		}
		if emailMatch {
			hit.Email = x.user.Email
		}
		found = append(found, ranked{hit: hit, rank: rank, joinedAt: joined(x)})
	}
	// The account map iterates randomly, so ordering must be explicit:
	// exact-email hits, then name-prefix, then substring — registration
	// time desc, id asc as the final deterministic tie-break.
	sort.Slice(found, func(i, j int) bool {
		if found[i].rank != found[j].rank {
			return found[i].rank < found[j].rank
		}
		if !found[i].joinedAt.Equal(found[j].joinedAt) {
			return found[i].joinedAt.After(found[j].joinedAt)
		}
		return found[i].hit.ID.String() < found[j].hit.ID.String()
	})
	if len(found) > limit {
		found = found[:limit]
	}
	out := make([]UserSearchHit, 0, len(found))
	for _, entry := range found {
		out = append(out, entry.hit)
	}
	return out
}

// PublicUsers lists the directory ordered by createdAt descending (cursor
// pagination over an offset encoded in the cursor token).  q filters by
// case-insensitive substring over displayName/signature.
func (s *Service) PublicUsers(q, cursor string, limit int) PublicUserPage {
	if s.db != nil {
		return s.sqlPublicUsers(q, cursor, limit)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries := make([]PublicUserSummary, 0, len(s.users))
	needle := strings.ToLower(strings.TrimSpace(q))
	for _, x := range s.users {
		if needle != "" &&
			!strings.Contains(strings.ToLower(x.profile.DisplayName), needle) &&
			!strings.Contains(strings.ToLower(x.profile.Signature), needle) {
			continue
		}
		// The first profile revision was written at registration and is
		// immutable — the public creation-time proxy.
		createdAt := x.profile.UpdatedAt
		if len(x.revisions) > 0 {
			createdAt = x.revisions[0].CreatedAt
		}
		entries = append(entries, PublicUserSummary{
			ID: x.user.ID, DisplayName: x.profile.DisplayName,
			Signature: x.profile.Signature, Role: x.user.Role, Tags: cloneTags(x.user.Tags),
			IsActive: x.user.IsActive, CreatedAt: createdAt,
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].CreatedAt.After(entries[j].CreatedAt) })
	offset := 0
	if cursor != "" {
		if decoded, err := base64.URLEncoding.DecodeString(cursor); err == nil {
			if parsed, err := strconv.Atoi(string(decoded)); err == nil && parsed >= 0 {
				offset = parsed
			}
		}
	}
	page := PublicUserPage{Items: []PublicUserSummary{}, Total: len(entries)}
	if offset < len(entries) {
		end := offset + limit
		if end > len(entries) {
			end = len(entries)
		}
		page.Items = entries[offset:end]
		if end < len(entries) {
			page.NextCursor = base64.URLEncoding.EncodeToString([]byte(strconv.Itoa(end)))
		}
	}
	return page
}

func (s *Service) PublicProfileByID(id uuid.UUID) (PublicProfile, bool) {
	if s.db != nil {
		return s.sqlProfile(id)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, x := range s.users {
		if x.user.ID == id {
			profile := x.profile
			profile.Role = x.user.Role
			profile.Tags = cloneTags(x.user.Tags)
			return profile, true
		}
	}
	return PublicProfile{}, false
}
func (s *Service) ProfileHistory(id uuid.UUID) ([]ProfileRevision, bool) {
	if s.db != nil {
		return s.sqlProfileHistory(id)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, x := range s.users {
		if x.user.ID == id {
			return append([]ProfileRevision(nil), x.revisions...), true
		}
	}
	return nil, false
}
func (s *Service) UpdateProfile(id uuid.UUID, input ProfileInput) (ProfileRevision, error) {
	if s.db != nil {
		return s.sqlUpdateProfile(id, input)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.accountByIDLocked(id)
	if x == nil {
		return ProfileRevision{}, ErrUnauthorized
	}
	next := x.profile
	if input.DisplayName != nil {
		next.DisplayName = strings.TrimSpace(*input.DisplayName)
	}
	if input.Bio != nil {
		next.Bio = strings.TrimSpace(*input.Bio)
	}
	if input.Signature != nil {
		next.Signature = strings.TrimSpace(*input.Signature)
	}
	if input.AvatarURL != nil {
		next.AvatarURL = strings.TrimSpace(*input.AvatarURL)
	}
	if next.DisplayName == "" || len(next.DisplayName) > 128 || len(next.Bio) > 4096 ||
		len(next.Signature) > 512 || !validAvatarURL(next.AvatarURL) ||
		!validRevisionReason(input.Reason) {
		return ProfileRevision{}, ErrInvalidProfile
	}
	if sameProfile(next, x.profile) {
		return x.revisions[len(x.revisions)-1], nil
	}
	x.user.DisplayName = next.DisplayName
	x.profile = next
	x.profile.UserID = id
	x.profile.UpdatedAt = time.Now().UTC()
	r := ProfileRevision{
		ID: uuid.New(), RevisionNo: len(x.revisions) + 1, Profile: x.profile,
		ChangedBy: id, Reason: strings.TrimSpace(input.Reason), CreatedAt: x.profile.UpdatedAt,
	}
	x.revisions = append(x.revisions, r)
	return r, nil
}
func sameProfile(a, b PublicProfile) bool {
	if a.UserID != b.UserID || a.DisplayName != b.DisplayName || a.Bio != b.Bio ||
		a.Signature != b.Signature || a.AvatarURL != b.AvatarURL || !a.UpdatedAt.Equal(b.UpdatedAt) || len(a.Tags) != len(b.Tags) {
		return false
	}
	for i := range a.Tags {
		if a.Tags[i] != b.Tags[i] {
			return false
		}
	}
	return true
}

func (s *Service) RestoreProfile(id, revisionID uuid.UUID, reason string) (ProfileRevision, error) {
	if s.db != nil {
		return s.sqlRestoreProfile(id, revisionID, reason)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.accountByIDLocked(id)
	if x == nil {
		return ProfileRevision{}, ErrUnauthorized
	}
	for _, old := range x.revisions {
		if old.ID == revisionID {
			if !validRevisionReason(reason) {
				return ProfileRevision{}, ErrInvalidProfile
			}
			x.user.DisplayName = old.Profile.DisplayName
			x.profile = old.Profile
			x.profile.UpdatedAt = time.Now().UTC()
			r := ProfileRevision{
				ID: uuid.New(), RevisionNo: len(x.revisions) + 1, Profile: x.profile,
				ChangedBy: id, Reason: strings.TrimSpace(reason), CreatedAt: x.profile.UpdatedAt,
			}
			x.revisions = append(x.revisions, r)
			return r, nil
		}
	}
	return ProfileRevision{}, ErrInvalidProfile
}
func (s *Service) UpdatePreferences(id uuid.UUID, input PreferencesInput) (User, error) {
	if s.db != nil {
		return s.sqlPreferences(id, input)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.accountByIDLocked(id)
	if x == nil {
		return User{}, ErrUnauthorized
	}
	if !validRevisionReason(input.Reason) {
		return User{}, ErrInvalidProfile
	}
	before := Preferences{PreferredLocale: x.user.PreferredLocale, DefaultCodeOpen: x.user.DefaultCodeOpen}
	if input.PreferredLocale != nil {
		locale := strings.TrimSpace(*input.PreferredLocale)
		if !validLocale(locale) {
			return User{}, ErrInvalidProfile
		}
		x.user.PreferredLocale = locale
	}
	if input.DefaultCodeOpen != nil {
		x.user.DefaultCodeOpen = *input.DefaultCodeOpen
	}
	appendPreferencesRevision(x, id, input.Reason, before, false)
	return x.user, nil
}

func appendPreferencesRevision(x *account, id uuid.UUID, reason string, before Preferences, force bool) {
	next := Preferences{PreferredLocale: x.user.PreferredLocale, DefaultCodeOpen: x.user.DefaultCodeOpen}
	if next == before && !force {
		return
	}
	created := time.Now().UTC()
	no := len(x.preferenceRevisions) + 1
	x.preferenceRevisions = append(x.preferenceRevisions, PreferencesRevision{
		ID: uuid.New(), RevisionNo: no, Preferences: next, ChangedBy: id,
		Reason: strings.TrimSpace(reason), CreatedAt: created,
	})
}

func (s *Service) PreferencesHistory(id uuid.UUID) ([]PreferencesRevision, bool) {
	if s.db != nil {
		return s.sqlPreferencesHistory(id)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, x := range s.users {
		if x.user.ID == id {
			return append([]PreferencesRevision(nil), x.preferenceRevisions...), true
		}
	}
	return nil, false
}

func (s *Service) PreferenceHistoryDetail(id, revisionID uuid.UUID) (PreferencesRevision, bool) {
	if s.db != nil {
		return s.sqlPreferenceHistoryDetail(id, revisionID)
	}
	revisions, ok := s.PreferencesHistory(id)
	if !ok {
		return PreferencesRevision{}, false
	}
	for _, revision := range revisions {
		if revision.ID == revisionID {
			return revision, true
		}
	}
	return PreferencesRevision{}, false
}

func (s *Service) RestorePreferences(id, revisionID uuid.UUID, reason string) (PreferencesRevision, error) {
	if s.db != nil {
		return s.sqlRestorePreferences(id, revisionID, reason)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.accountByIDLocked(id)
	if x == nil || !validRevisionReason(reason) {
		return PreferencesRevision{}, ErrInvalidProfile
	}
	for _, revision := range x.preferenceRevisions {
		if revision.ID == revisionID {
			before := Preferences{PreferredLocale: x.user.PreferredLocale, DefaultCodeOpen: x.user.DefaultCodeOpen}
			x.user.PreferredLocale = revision.Preferences.PreferredLocale
			x.user.DefaultCodeOpen = revision.Preferences.DefaultCodeOpen
			appendPreferencesRevision(x, id, reason, before, true)
			return x.preferenceRevisions[len(x.preferenceRevisions)-1], nil
		}
	}
	return PreferencesRevision{}, ErrInvalidProfile
}
func (s *Service) ChangeEmail(id uuid.UUID, currentPassword, newEmail string) (User, error) {
	if s.db != nil {
		return s.sqlEmail(id, currentPassword, newEmail)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.accountByIDLocked(id)
	if x == nil || bcrypt.CompareHashAndPassword(x.hash, []byte(currentPassword)) != nil {
		return User{}, ErrUnauthorized
	}
	newEmail, err := normalizeEmail(newEmail)
	if err != nil {
		return User{}, err
	}
	if other, exists := s.users[newEmail]; exists && other != x {
		return User{}, ErrEmailExists
	}
	if newEmail == x.user.Email {
		return x.user, nil
	}
	delete(s.users, x.user.Email)
	x.user.Email = newEmail
	s.users[newEmail] = x
	s.revokeRefreshLocked(id)
	return x.user, nil
}
func (s *Service) ChangePassword(id uuid.UUID, currentPassword, newPassword string) error {
	if s.db != nil {
		return s.sqlPassword(id, currentPassword, newPassword)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.accountByIDLocked(id)
	if x == nil || bcrypt.CompareHashAndPassword(x.hash, []byte(currentPassword)) != nil {
		return ErrUnauthorized
	}
	if err := validatePassword(newPassword); err != nil {
		return err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	x.hash = h
	s.revokeRefreshLocked(id)
	return nil
}

func validAvatarURL(raw string) bool {
	return assetref.IsURLOrImageReference(raw)
}
func validLocale(locale string) bool {
	return locale == "zh-CN" || locale == "en-US"
}
func normalizeEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || len(email) > 320 {
		return "", ErrInvalidProfile
	}
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email {
		return "", ErrInvalidProfile
	}
	return email, nil
}
func validatePassword(password string) error {
	if len(password) < 12 || len(password) > 72 {
		return ErrInvalidProfile
	}
	return nil
}

func validRevisionReason(reason string) bool {
	reason = strings.TrimSpace(reason)
	return len(reason) <= 2048
}
func (s *Service) accountByIDLocked(id uuid.UUID) *account {
	for _, x := range s.users {
		if x.user.ID == id {
			return x
		}
	}
	return nil
}
func (s *Service) revokeRefreshLocked(id uuid.UUID) {
	for token, userID := range s.refresh {
		if userID == id {
			delete(s.refresh, token)
		}
	}
	for token, entry := range s.rotated {
		if entry.user == id {
			delete(s.rotated, token)
		}
	}
}
func (s *Service) ContextUser(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userKey{}).(User)
	return u, ok
}

type userKey struct{}

func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}
