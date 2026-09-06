package auth

import (
	"testing"
	"time"
)

func TestRegisterLoginAndRefreshRotation(t *testing.T) {
	s := New("access-secret", "refresh-secret", time.Minute, time.Hour)
	u, access, err := s.Register("User@Example.com", "password123", "User")
	if err != nil || access == "" || u.Email != "user@example.com" {
		t.Fatalf("register failed: user=%+v token=%q err=%v", u, access, err)
	}
	if _, err := s.ParseAccess(access); err != nil {
		t.Fatalf("access token should parse: %v", err)
	}
	loggedIn, _, err := s.Login("user@example.com", "password123")
	if err != nil || loggedIn.ID != u.ID {
		t.Fatalf("login failed: user=%+v err=%v", loggedIn, err)
	}
	refresh := s.NewRefreshToken(u)
	if _, _, err := s.RotateRefreshToken(refresh); err != nil {
		t.Fatalf("refresh failed: %v", err)
	}
	if _, _, err := s.RotateRefreshToken(refresh); err == nil {
		t.Fatal("refresh token replay should fail")
	}
}
