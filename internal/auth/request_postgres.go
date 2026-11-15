package auth

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"

	"hsoj/internal/audit"
)

func (s *Service) sqlRegisterSession(ctx context.Context, req AuthRequest, email, password, name string) (IssuedSession, error) {
	return s.sqlRegisterRequest(ctx, req, email, password, name, true)
}

func (s *Service) sqlRegisterRequest(ctx context.Context, req AuthRequest, email, password, name string, record bool) (IssuedSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var registrationOpen bool
	if err := s.db.QueryRowContext(ctx, `SELECT registration_enabled FROM auth.login_settings ORDER BY revision_no DESC LIMIT 1`).Scan(&registrationOpen); err != nil {
		return IssuedSession{}, err
	}
	if !registrationOpen {
		return IssuedSession{}, ErrRegistrationClosed
	}
	email, err := normalizeEmail(email)
	if err != nil {
		return IssuedSession{}, err
	}
	if err := validatePassword(password); err != nil {
		return IssuedSession{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 128 {
		return IssuedSession{}, ErrInvalidProfile
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return IssuedSession{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return IssuedSession{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(742101)`); err != nil {
		return IssuedSession{}, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(742102)`); err != nil {
		return IssuedSession{}, err
	}
	var enabled bool
	var days int
	if err := tx.QueryRowContext(ctx, `SELECT registration_enabled,persistence_days FROM auth.login_settings ORDER BY revision_no DESC LIMIT 1`).Scan(&enabled, &days); err != nil {
		return IssuedSession{}, err
	}
	if !enabled {
		return IssuedSession{}, ErrRegistrationClosed
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auth.users)`).Scan(&exists); err != nil {
		return IssuedSession{}, err
	}
	u := User{ID: uuid.New(), Email: email, DisplayName: name, PreferredLocale: "zh-CN", Role: "user", IsActive: true}
	if !exists {
		u.Role = "admin"
	}
	profile := PublicProfile{UserID: u.ID, DisplayName: name, UpdatedAt: time.Now().UTC()}
	raw, err := json.Marshal(profile)
	if err != nil {
		return IssuedSession{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth.users(id,email,display_name,password_hash,role,preferred_locale,profile) VALUES($1,$2,$3,$4,$5,$6,$7)`, u.ID, email, name, string(hash), u.Role, u.PreferredLocale, raw); err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return IssuedSession{}, ErrEmailExists
		}
		return IssuedSession{}, err
	}
	revision := ProfileRevision{ID: uuid.New(), RevisionNo: 1, Profile: profile, ChangedBy: u.ID, Reason: "register", CreatedAt: profile.UpdatedAt}
	raw, err = json.Marshal(revision)
	if err != nil {
		return IssuedSession{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth.profile_revisions(id,user_id,revision_no,data) VALUES($1,$2,1,$3)`, revision.ID, u.ID, raw); err != nil {
		return IssuedSession{}, err
	}
	result := IssuedSession{User: u, AccessToken: s.Refresh(u)}
	if record {
		result.RefreshTTL = time.Duration(days) * 24 * time.Hour
		result.RefreshToken, err = s.insertSessionTx(ctx, tx, u, result.RefreshTTL)
		if err != nil {
			return IssuedSession{}, err
		}
		if err := insertAuthEvent(ctx, tx, "register_success", u.ID, req, "register", ""); err != nil {
			return IssuedSession{}, err
		}
		if err := insertAuthEvent(ctx, tx, "access_token_issued", u.ID, req, "register", ""); err != nil {
			return IssuedSession{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return IssuedSession{}, err
	}
	return result, nil
}

func (s *Service) sqlLoginSession(ctx context.Context, req AuthRequest, email, password string) (IssuedSession, error) {
	return s.sqlLoginRequest(ctx, req, email, password, true)
}

func (s *Service) sqlLoginRequest(ctx context.Context, req AuthRequest, email, password string, record bool) (IssuedSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	loginEmail := strings.ToLower(strings.TrimSpace(email))
	user, err := scanAccount(s.db.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM auth.users WHERE email=$1`, loginEmail))
	if errors.Is(err, sql.ErrNoRows) {
		if record {
			if auditErr := s.recordLoginFailure(ctx, req); auditErr != nil {
				return IssuedSession{}, auditErr
			}
		}
		return IssuedSession{}, ErrUnauthorized
	}
	if err != nil {
		return IssuedSession{}, err
	}
	if !user.user.IsActive || bcrypt.CompareHashAndPassword(user.hash, []byte(password)) != nil {
		if record {
			if auditErr := s.recordLoginFailure(ctx, req); auditErr != nil {
				return IssuedSession{}, auditErr
			}
		}
		return IssuedSession{}, ErrUnauthorized
	}
	verifiedID := user.user.ID
	verifiedEmail := user.user.Email
	verifiedHash := append([]byte(nil), user.hash...)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return IssuedSession{}, err
	}
	defer tx.Rollback()
	locked, err := scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM auth.users WHERE id=$1 FOR UPDATE`, verifiedID))
	if errors.Is(err, sql.ErrNoRows) {
		if record {
			if auditErr := insertAuthEvent(ctx, tx, "login_failure", uuid.Nil, req, "login", ""); auditErr != nil {
				return IssuedSession{}, auditErr
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return IssuedSession{}, commitErr
			}
		}
		return IssuedSession{}, ErrUnauthorized
	}
	if err != nil {
		return IssuedSession{}, err
	}
	if !locked.user.IsActive || locked.user.Email != verifiedEmail || locked.user.Email != loginEmail || !bytes.Equal(locked.hash, verifiedHash) {
		if record {
			if err := insertAuthEvent(ctx, tx, "login_failure", uuid.Nil, req, "login", ""); err != nil {
				return IssuedSession{}, err
			}
			if err := tx.Commit(); err != nil {
				return IssuedSession{}, err
			}
		}
		return IssuedSession{}, ErrUnauthorized
	}
	user = locked
	result := IssuedSession{User: user.user, AccessToken: s.Refresh(user.user)}
	if record {
		var days int
		if err := tx.QueryRowContext(ctx, `SELECT persistence_days FROM auth.login_settings ORDER BY revision_no DESC LIMIT 1`).Scan(&days); err != nil {
			return IssuedSession{}, err
		}
		result.RefreshTTL = time.Duration(days) * 24 * time.Hour
		result.RefreshToken, err = s.insertSessionTx(ctx, tx, user.user, result.RefreshTTL)
		if err != nil {
			return IssuedSession{}, err
		}
		if err := insertAuthEvent(ctx, tx, "login_success", user.user.ID, req, "login", ""); err != nil {
			return IssuedSession{}, err
		}
		if err := insertAuthEvent(ctx, tx, "access_token_issued", user.user.ID, req, "login", ""); err != nil {
			return IssuedSession{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return IssuedSession{}, err
	}
	return result, nil
}

func (s *Service) recordLoginFailure(ctx context.Context, req AuthRequest) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertAuthEvent(ctx, tx, "login_failure", uuid.Nil, req, "login", ""); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) sqlRefreshSession(ctx context.Context, req AuthRequest, refreshToken string) (IssuedSession, error) {
	u, refresh, rotation, ttl, err := s.sqlRotateWithStatus(ctx, refreshToken, &req)
	if err != nil {
		return IssuedSession{}, err
	}
	return IssuedSession{User: u, AccessToken: s.Refresh(u), RefreshToken: refresh, Rotation: rotation, RefreshTTL: ttl}, nil
}

func (s *Service) sqlChangeEmailSession(ctx context.Context, req AuthRequest, id uuid.UUID, currentPassword, newEmail string) (IssuedSession, error) {
	_, issued, err := s.sqlMutateAccountWithSession(ctx, id, func(x *account, tx *sql.Tx) error {
		return applyEmailChange(x, tx, id, currentPassword, newEmail)
	}, &req, "email_change")
	return issued, err
}

func (s *Service) sqlChangePasswordSession(ctx context.Context, req AuthRequest, id uuid.UUID, currentPassword, newPassword string) (IssuedSession, error) {
	_, issued, err := s.sqlMutateAccountWithSession(ctx, id, func(x *account, tx *sql.Tx) error {
		return applyPasswordChange(x, tx, id, currentPassword, newPassword)
	}, &req, "password_change")
	return issued, err
}

func (s *Service) insertSessionTx(ctx context.Context, tx *sql.Tx, user User, ttl time.Duration) (string, error) {
	token, expires := s.mintSession(user, ttl)
	_, err := tx.ExecContext(ctx, `INSERT INTO auth.sessions(token_hash,user_id,expires_at) VALUES($1,$2,$3)`, tokenHash(token), user.ID, expires)
	if err != nil {
		return "", err
	}
	return token, nil
}

func insertAuthEvent(ctx context.Context, tx *sql.Tx, action string, actor uuid.UUID, req AuthRequest, flow, rotation string) error {
	detail := map[string]any{"ip": req.IP, "flow": flow}
	if rotation != "" {
		detail["rotation"] = rotation
	}
	event := audit.Event{
		Source: audit.SourceAuth, Action: action, ActorID: actor,
		Summary: authEventSummary(action), Detail: detail,
	}
	if actor != uuid.Nil {
		event.TargetType = "user"
		event.TargetID = actor.String()
	}
	return audit.InsertTx(ctx, tx, event)
}

func authEventSummary(action string) string {
	switch action {
	case "register_success":
		return "用户注册成功"
	case "login_success":
		return "用户登录成功"
	case "login_failure":
		return "用户登录失败"
	case "access_token_issued":
		return "已签发访问令牌"
	default:
		return "认证事件"
	}
}
