package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// UseDatabase installs the authoritative account/session repository. Nothing
// is restored into service maps: every lookup sees committed PostgreSQL rows.
func (s *Service) UseDatabase(db *sql.DB) error {
	s.db = db
	check, err := db.Query(`SELECT registration_enabled FROM auth.login_settings LIMIT 0`)
	if err != nil {
		return err
	}
	check.Close()
	_, err = db.Exec(`INSERT INTO auth.login_settings(revision_no,id,persistence_days,changed_by,reason) VALUES(1,$1,$2,$3,'initial configuration') ON CONFLICT(revision_no) DO NOTHING`, uuid.New(), int(s.refreshTTL/(24*time.Hour)), uuid.Nil)
	return err
}

type accountQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

const accountColumns = `id,email,display_name,role::text,is_active,preferred_locale,default_code_open,password_hash,profile`

func scanAccount(row interface{ Scan(...any) error }) (*account, error) {
	x := &account{}
	var hash string
	var profile []byte
	err := row.Scan(&x.user.ID, &x.user.Email, &x.user.DisplayName, &x.user.Role, &x.user.IsActive, &x.user.PreferredLocale, &x.user.DefaultCodeOpen, &hash, &profile)
	if err != nil {
		return nil, err
	}
	x.hash = []byte(hash)
	if err := json.Unmarshal(profile, &x.profile); err != nil {
		return nil, err
	}
	return x, nil
}

func loadAccount(ctx context.Context, q accountQuery, id uuid.UUID, lock bool) (*account, error) {
	suffix := ""
	if lock {
		suffix = " FOR UPDATE"
	}
	x, err := scanAccount(q.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM auth.users WHERE id=$1`+suffix, id))
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT data FROM auth.profile_revisions WHERE user_id=$1 ORDER BY revision_no`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var revision ProfileRevision
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &revision); err != nil {
			return nil, err
		}
		x.revisions = append(x.revisions, revision)
	}
	return x, rows.Err()
}

func (s *Service) sqlRegister(email, password, name string) (User, string, error) {
	issued, err := s.sqlRegisterRequest(context.Background(), AuthRequest{}, email, password, name, false)
	return issued.User, issued.AccessToken, err
}

func (s *Service) sqlLogin(email, password string) (User, string, error) {
	issued, err := s.sqlLoginRequest(context.Background(), AuthRequest{}, email, password, false)
	return issued.User, issued.AccessToken, err
}

func (s *Service) sqlUser(id uuid.UUID) (User, bool) {
	x, err := scanAccount(s.db.QueryRow(`SELECT `+accountColumns+` FROM auth.users WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, false
	}
	if err != nil {
		panic(err)
	}
	return x.user, true
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Service) mintSession(u User, ttl time.Duration) (string, time.Time) {
	expires := time.Now().Add(ttl)
	claims := jwt.MapClaims{"sub": u.ID.String(), "email": u.Email, "typ": "refresh", "jti": uuid.NewString(), "exp": expires.Unix(), "iat": time.Now().Unix()}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.refreshSecret))
	if err != nil {
		panic(err)
	}
	return token, expires
}

// Grace responses are encrypted at rest. A database reader must not obtain
// bearer refresh credentials from the retry ledger.
func (s *Service) sessionCipher() cipher.AEAD {
	key := sha256.Sum256([]byte("hsoj:session-grace:" + s.refreshSecret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return aead
}
func (s *Service) sealSession(token string) []byte {
	aead := s.sessionCipher()
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return aead.Seal(nonce, nonce, []byte(token), nil)
}
func (s *Service) openSession(raw []byte) (string, error) {
	aead := s.sessionCipher()
	if len(raw) < aead.NonceSize() {
		return "", ErrUnauthorized
	}
	token, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], nil)
	return string(token), err
}

func (s *Service) sqlNewSession(u User) string {
	token, expires := s.mintSession(u, s.RefreshTTL())
	_, err := s.db.Exec(`INSERT INTO auth.sessions(token_hash,user_id,expires_at) VALUES($1,$2,$3)`, tokenHash(token), u.ID, expires)
	if err != nil {
		panic(err)
	}
	return token
}

func (s *Service) sqlRotateWithStatus(ctx context.Context, token string, request *AuthRequest) (User, string, string, time.Duration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	parsed, err := jwt.Parse(token, func(*jwt.Token) (any, error) { return []byte(s.refreshSecret), nil }, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || !parsed.Valid {
		return User{}, "", "", 0, ErrUnauthorized
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok || claims["typ"] != "refresh" {
		return User{}, "", "", 0, ErrUnauthorized
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, "", "", 0, err
	}
	defer tx.Rollback()
	sub, ok := claims["sub"].(string)
	if !ok {
		return User{}, "", "", 0, ErrUnauthorized
	}
	actor, err := uuid.Parse(sub)
	if err != nil {
		return User{}, "", "", 0, ErrUnauthorized
	}
	x, err := loadAccount(ctx, tx, actor, true)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, "", "", 0, ErrUnauthorized
	}
	if err != nil {
		return User{}, "", "", 0, err
	}
	if !x.user.IsActive {
		return User{}, "", "", 0, ErrUnauthorized
	}
	var user uuid.UUID
	var expires time.Time
	var revoked, grace sql.NullTime
	var sealed []byte
	var successor sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT user_id,expires_at,revoked_at,successor_hash,successor_token,grace_until FROM auth.sessions WHERE token_hash=$1 FOR UPDATE`, tokenHash(token)).Scan(&user, &expires, &revoked, &successor, &sealed, &grace)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, "", "", 0, ErrUnauthorized
	}
	if err != nil {
		return User{}, "", "", 0, err
	}
	if claims["sub"] != user.String() || time.Now().After(expires) {
		return User{}, "", "", 0, ErrUnauthorized
	}
	if revoked.Valid {
		if !grace.Valid || time.Now().After(grace.Time) || !successor.Valid {
			return User{}, "", "", 0, ErrUnauthorized
		}
		var usable bool
		if err := tx.QueryRowContext(ctx, `SELECT revoked_at IS NULL AND expires_at>now() FROM auth.sessions WHERE token_hash=$1`, successor.String).Scan(&usable); err != nil {
			return User{}, "", "", 0, err
		}
		if !usable {
			return User{}, "", "", 0, ErrUnauthorized
		}
		next, err := s.openSession(sealed)
		if err != nil {
			return User{}, "", "", 0, err
		}
		var days int
		if err := tx.QueryRowContext(ctx, `SELECT persistence_days FROM auth.login_settings ORDER BY revision_no DESC LIMIT 1`).Scan(&days); err != nil {
			return User{}, "", "", 0, err
		}
		ttl := time.Duration(days) * 24 * time.Hour
		if request != nil {
			if err := insertAuthEvent(ctx, tx, "access_token_issued", x.user.ID, *request, "refresh", "grace_replay"); err != nil {
				return User{}, "", "", 0, err
			}
		}
		if err := tx.Commit(); err != nil {
			return User{}, "", "", 0, err
		}
		return x.user, next, "grace_replay", ttl, nil
	}
	var days int
	if err := tx.QueryRowContext(ctx, `SELECT persistence_days FROM auth.login_settings ORDER BY revision_no DESC LIMIT 1`).Scan(&days); err != nil {
		return User{}, "", "", 0, err
	}
	next, nextExpires := s.mintSession(x.user, time.Duration(days)*24*time.Hour)
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth.sessions(token_hash,user_id,expires_at) VALUES($1,$2,$3)`, tokenHash(next), user, nextExpires); err != nil {
		return User{}, "", "", 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth.sessions SET revoked_at=now(),successor_hash=$2,successor_token=$3,grace_until=$4 WHERE token_hash=$1`, tokenHash(token), tokenHash(next), s.sealSession(next), time.Now().Add(rotateGrace)); err != nil {
		return User{}, "", "", 0, err
	}
	if request != nil {
		if err := insertAuthEvent(ctx, tx, "access_token_issued", x.user.ID, *request, "refresh", "rotated"); err != nil {
			return User{}, "", "", 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return User{}, "", "", 0, err
	}
	return x.user, next, "rotated", time.Duration(days) * 24 * time.Hour, nil
}

func (s *Service) sqlRevoke(token string) {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		panic(err)
	}
	defer tx.Rollback()
	var id uuid.UUID
	err = tx.QueryRowContext(ctx, `SELECT user_id FROM auth.sessions WHERE token_hash=$1`, tokenHash(token)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		panic(err)
	}
	if _, err := loadAccount(ctx, tx, id, true); err != nil {
		panic(err)
	}
	_, err = tx.ExecContext(ctx, `WITH RECURSIVE chain AS(SELECT token_hash,successor_hash FROM auth.sessions WHERE token_hash=$1 UNION SELECT s.token_hash,s.successor_hash FROM auth.sessions s JOIN chain c ON s.token_hash=c.successor_hash) UPDATE auth.sessions SET revoked_at=now(),grace_until=NULL,successor_token=NULL WHERE token_hash IN(SELECT token_hash FROM chain)`, tokenHash(token))
	if err != nil {
		panic(err)
	}
	if err := tx.Commit(); err != nil {
		panic(err)
	}
}

func (s *Service) sqlMutateAccount(id uuid.UUID, run func(*account, *sql.Tx) error, changes ...accountChange) (*account, error) {
	x, _, err := s.sqlMutateAccountWithSession(context.Background(), id, run, nil, "", changes...)
	return x, err
}

func (s *Service) sqlMutateAccountWithSession(ctx context.Context, id uuid.UUID, run func(*account, *sql.Tx) error, request *AuthRequest, flow string, changes ...accountChange) (*account, IssuedSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, IssuedSession{}, err
	}
	defer tx.Rollback()
	x, err := loadAccount(ctx, tx, id, true)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, IssuedSession{}, ErrUnauthorized
	}
	if err != nil {
		return nil, IssuedSession{}, err
	}
	if request != nil && !x.user.IsActive {
		return nil, IssuedSession{}, ErrUnauthorized
	}
	before := x.user
	oldRevisions := len(x.revisions)
	if err := run(x, tx); err != nil {
		return nil, IssuedSession{}, err
	}
	profile, err := json.Marshal(x.profile)
	if err != nil {
		return nil, IssuedSession{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE auth.users SET email=$2,display_name=$3,password_hash=$4,role=$5,is_active=$6,preferred_locale=$7,default_code_open=$8,profile=$9 WHERE id=$1`, id, x.user.Email, x.user.DisplayName, string(x.hash), x.user.Role, x.user.IsActive, x.user.PreferredLocale, x.user.DefaultCodeOpen, profile)
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return nil, IssuedSession{}, ErrEmailExists
		}
		return nil, IssuedSession{}, err
	}
	for _, revision := range x.revisions[oldRevisions:] {
		raw, err := json.Marshal(revision)
		if err != nil {
			return nil, IssuedSession{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO auth.profile_revisions(id,user_id,revision_no,data) VALUES($1,$2,$3,$4)`, revision.ID, id, revision.RevisionNo, raw); err != nil {
			return nil, IssuedSession{}, err
		}
	}
	change := accountChange{id, "account_update", "account change"}
	source := "user"
	if request != nil {
		switch flow {
		case "email_change", "password_change":
			change.Action = flow
			change.Reason = ""
		}
	}
	if len(changes) > 0 {
		change = changes[0]
		source = "admin"
	}
	detail, _ := json.Marshal(map[string]any{"before": before, "after": x.user})
	summary := change.Action
	if request != nil && flow == "email_change" {
		summary = "修改了账号邮箱"
	}
	if request != nil && flow == "password_change" {
		summary = "修改了账号密码"
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) VALUES($1,$2,$3,$4,'user',$5,$6,$7,$8)`, uuid.New(), source, change.Action, change.Actor, id.String(), summary, change.Reason, detail); err != nil {
		return nil, IssuedSession{}, err
	}
	issued := IssuedSession{User: x.user}
	if request != nil {
		var days int
		if err := tx.QueryRowContext(ctx, `SELECT persistence_days FROM auth.login_settings ORDER BY revision_no DESC LIMIT 1`).Scan(&days); err != nil {
			return nil, IssuedSession{}, err
		}
		issued.RefreshTTL = time.Duration(days) * 24 * time.Hour
		issued.AccessToken = s.Refresh(x.user)
		issued.RefreshToken, err = s.insertSessionTx(ctx, tx, x.user, issued.RefreshTTL)
		if err != nil {
			return nil, IssuedSession{}, err
		}
		if err := insertAuthEvent(ctx, tx, "access_token_issued", x.user.ID, *request, flow, ""); err != nil {
			return nil, IssuedSession{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, IssuedSession{}, err
	}
	return x, issued, nil
}

func revokeUserSessions(tx *sql.Tx, id uuid.UUID) error {
	_, err := tx.Exec(`UPDATE auth.sessions SET revoked_at=now(),grace_until=NULL,successor_token=NULL WHERE user_id=$1`, id)
	return err
}

func (s *Service) sqlCurrentSettings() LoginSettingsRevision {
	var current LoginSettingsRevision
	if err := s.db.QueryRow(`SELECT id,revision_no,persistence_days,registration_enabled,changed_by,reason,created_at FROM auth.login_settings ORDER BY revision_no DESC LIMIT 1`).Scan(&current.ID, &current.RevisionNo, &current.PersistenceDays, &current.RegistrationEnabled, &current.ChangedBy, &current.Reason, &current.CreatedAt); err != nil {
		panic(err)
	}
	return current
}

func (s *Service) sqlSettingsHistory() []LoginSettingsRevision {
	rows, err := s.db.Query(`SELECT id,revision_no,persistence_days,registration_enabled,changed_by,reason,created_at FROM auth.login_settings ORDER BY revision_no DESC`)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	out := []LoginSettingsRevision{}
	for rows.Next() {
		var revision LoginSettingsRevision
		if err := rows.Scan(&revision.ID, &revision.RevisionNo, &revision.PersistenceDays, &revision.RegistrationEnabled, &revision.ChangedBy, &revision.Reason, &revision.CreatedAt); err != nil {
			panic(err)
		}
		out = append(out, revision)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out
}

func (s *Service) sqlUpdateSettings(actor uuid.UUID, input LoginSettingsInput) (LoginSettingsRevision, error) {
	u, ok := s.sqlUser(actor)
	if !ok || !u.IsActive || u.Role != "admin" {
		return LoginSettingsRevision{}, ErrUnauthorized
	}
	if input.PersistenceDays < 1 || input.PersistenceDays > 3650 || strings.TrimSpace(input.Reason) == "" || !validRevisionReason(input.Reason) {
		return LoginSettingsRevision{}, ErrInvalidProfile
	}
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LoginSettingsRevision{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(742102)`); err != nil {
		return LoginSettingsRevision{}, err
	}
	var current int
	if err := tx.QueryRowContext(ctx, `SELECT revision_no FROM auth.login_settings ORDER BY revision_no DESC LIMIT 1`).Scan(&current); err != nil {
		return LoginSettingsRevision{}, err
	}
	if current != input.ExpectedRevision {
		return LoginSettingsRevision{}, ErrSettingsConflict
	}
	r := LoginSettingsRevision{ID: uuid.New(), PersistenceDays: input.PersistenceDays, RegistrationEnabled: input.RegistrationEnabled, ChangedBy: actor, Reason: strings.TrimSpace(input.Reason), CreatedAt: time.Now().UTC()}
	err = tx.QueryRowContext(ctx, `INSERT INTO auth.login_settings(revision_no,id,persistence_days,registration_enabled,changed_by,reason,created_at) SELECT COALESCE(max(revision_no),0)+1,$1,$2,$3,$4,$5,$6 FROM auth.login_settings RETURNING revision_no`, r.ID, input.PersistenceDays, input.RegistrationEnabled, actor, r.Reason, r.CreatedAt).Scan(&r.RevisionNo)
	if err != nil {
		return r, err
	}
	detail, _ := json.Marshal(r)
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) VALUES($1,'admin','login_settings_update',$2,'login_settings',$3,'authentication settings updated',$4,$5)`, uuid.New(), actor, r.ID.String(), r.Reason, detail); err != nil {
		return r, err
	}
	return r, tx.Commit()
}
