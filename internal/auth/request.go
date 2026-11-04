package auth

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// AuthRequest contains the request attribute recorded with authentication
// events. IP must already have been resolved by the HTTP layer using the
// configured trusted proxy ranges.
type AuthRequest struct {
	IP string
}

// IssuedSession is returned only after the request's SQL transaction commits.
// It is an internal result, not an HTTP response type.
type IssuedSession struct {
	User         User
	AccessToken  string
	RefreshToken string
	Rotation     string
	RefreshTTL   time.Duration
}

func (s *Service) RegisterSession(ctx context.Context, req AuthRequest, email, password, name string) (IssuedSession, error) {
	if s.db != nil {
		return s.sqlRegisterSession(ctx, req, email, password, name)
	}
	u, access, err := s.Register(email, password, name)
	if err != nil {
		return IssuedSession{}, err
	}
	return IssuedSession{User: u, AccessToken: access, RefreshToken: s.NewRefreshToken(u), RefreshTTL: s.RefreshTTL()}, nil
}

func (s *Service) LoginSession(ctx context.Context, req AuthRequest, email, password string) (IssuedSession, error) {
	if s.db != nil {
		return s.sqlLoginSession(ctx, req, email, password)
	}
	u, access, err := s.Login(email, password)
	if err != nil {
		return IssuedSession{}, err
	}
	return IssuedSession{User: u, AccessToken: access, RefreshToken: s.NewRefreshToken(u), RefreshTTL: s.RefreshTTL()}, nil
}

func (s *Service) RefreshSession(ctx context.Context, req AuthRequest, refreshToken string) (IssuedSession, error) {
	if s.db != nil {
		return s.sqlRefreshSession(ctx, req, refreshToken)
	}
	u, refresh, rotation, ttl, err := s.RotateRefreshTokenWithStatus(refreshToken)
	if err != nil {
		return IssuedSession{}, err
	}
	return IssuedSession{User: u, AccessToken: s.Refresh(u), RefreshToken: refresh, Rotation: rotation, RefreshTTL: ttl}, nil
}

func (s *Service) ChangeEmailSession(ctx context.Context, req AuthRequest, userID uuid.UUID, currentPassword, newEmail string) (IssuedSession, error) {
	if s.db != nil {
		return s.sqlChangeEmailSession(ctx, req, userID, currentPassword, newEmail)
	}
	u, err := s.ChangeEmail(userID, currentPassword, newEmail)
	if err != nil {
		return IssuedSession{}, err
	}
	return IssuedSession{User: u, AccessToken: s.Refresh(u), RefreshToken: s.NewRefreshToken(u), RefreshTTL: s.RefreshTTL()}, nil
}

func (s *Service) ChangePasswordSession(ctx context.Context, req AuthRequest, userID uuid.UUID, currentPassword, newPassword string) (IssuedSession, error) {
	if s.db != nil {
		return s.sqlChangePasswordSession(ctx, req, userID, currentPassword, newPassword)
	}
	if err := s.ChangePassword(userID, currentPassword, newPassword); err != nil {
		return IssuedSession{}, err
	}
	u, ok := s.UserByID(userID)
	if !ok {
		return IssuedSession{}, ErrUnauthorized
	}
	return IssuedSession{User: u, AccessToken: s.Refresh(u), RefreshToken: s.NewRefreshToken(u), RefreshTTL: s.RefreshTTL()}, nil
}
