package auth

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func ptr[T any](value T) *T { return &value }

func TestRegisterLoginAndRefreshRotation(t *testing.T) {
	s := New("access-secret", "refresh-secret", time.Minute, time.Hour)
	u, access, err := s.Register("User@Example.com", "password1234", "User")
	if err != nil || access == "" || u.Email != "user@example.com" {
		t.Fatalf("register failed: user=%+v token=%q err=%v", u, access, err)
	}
	if _, err := s.ParseAccess(access); err != nil {
		t.Fatalf("access token should parse: %v", err)
	}
	loggedIn, _, err := s.Login("user@example.com", "password1234")
	if err != nil || loggedIn.ID != u.ID {
		t.Fatalf("login failed: user=%+v err=%v", loggedIn, err)
	}
	refresh := s.NewRefreshToken(u)
	if _, err := s.ParseAccess(refresh); err == nil {
		t.Fatal("refresh token accepted as an access token")
	}
	if _, _, err := s.RotateRefreshToken(refresh); err != nil {
		t.Fatalf("refresh failed: %v", err)
	}
	if _, _, err := s.RotateRefreshToken(refresh); err == nil {
		t.Fatal("refresh token replay should fail")
	}
}

func TestProfileHistoryAndSensitiveChanges(t *testing.T) {
	s := New("access-secret", "refresh-secret", time.Minute, time.Hour)
	u, _, err := s.Register("profile@example.com", "password1234", "Original")
	if err != nil {
		t.Fatal(err)
	}
	revision, err := s.UpdateProfile(u.ID, ProfileInput{
		DisplayName: ptr("Changed"), Bio: ptr("About me"), Signature: ptr("-- me"),
	})
	if err != nil || revision.RevisionNo != 2 {
		t.Fatalf("profile update: %#v %v", revision, err)
	}
	public, ok := s.PublicProfileByID(u.ID, uuid.Nil)
	if !ok || public.DisplayName != "Changed" || public.Bio != "About me" || public.Signature != "-- me" {
		t.Fatalf("unexpected public profile: %#v", public)
	}
	partial, err := s.UpdateProfile(u.ID, ProfileInput{Signature: ptr("new signature")})
	if err != nil || partial.RevisionNo != 3 || partial.Profile.DisplayName != "Changed" || partial.Profile.Bio != "About me" {
		t.Fatalf("partial profile update: %#v %v", partial, err)
	}
	noOp, err := s.UpdateProfile(u.ID, ProfileInput{})
	if err != nil || noOp.RevisionNo != 3 {
		t.Fatalf("profile no-op should return current revision: %#v %v", noOp, err)
	}
	history, ok := s.ProfileHistory(u.ID)
	if !ok || len(history) != 3 {
		t.Fatalf("unexpected history: %#v", history)
	}
	restored, err := s.RestoreProfile(u.ID, history[0].ID, "restore profile regression")
	if err != nil || restored.RevisionNo != 4 || restored.Profile.DisplayName != "Original" {
		t.Fatalf("restore: %#v %v", restored, err)
	}
	_, err = s.UpdateProfile(u.ID, ProfileInput{ProfileVisibility: ptr(ProfileVisibilityPrivate)})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.PublicProfileByID(u.ID, uuid.Nil); ok {
		t.Fatal("anonymous viewer should not see a private profile")
	}
	if _, ok := s.PublicProfileByID(u.ID, u.ID); !ok {
		t.Fatal("profile owner should see a private profile")
	}
	if _, err := s.UpdateProfile(u.ID, ProfileInput{ProfileVisibility: ptr(ProfileVisibilityRegistered)}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.PublicProfileByID(u.ID, uuid.Nil); ok {
		t.Fatal("anonymous viewer should not see a registered-only profile")
	}
	other, _, err := s.Register("other@example.com", "password1234", "Other")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.PublicProfileByID(u.ID, other.ID); !ok {
		t.Fatal("registered viewer should see a registered-only profile")
	}
	preferred, err := s.UpdatePreferences(u.ID, PreferencesInput{PreferredLocale: ptr("en-US"), DefaultCodeOpen: ptr(true)})
	if err != nil || !preferred.DefaultCodeOpen {
		t.Fatalf("default open-source preference: %#v %v", preferred, err)
	}
	if _, err := s.UpdatePreferences(u.ID, PreferencesInput{PreferredLocale: ptr("fr-FR")}); err == nil {
		t.Fatal("unsupported locale accepted")
	}
	if _, err := s.ChangeEmail(u.ID, "wrong", "new@example.com"); err == nil {
		t.Fatal("email change accepted wrong password")
	}
	if _, err := s.ChangeEmail(u.ID, "password1234", "not-an-email"); err == nil {
		t.Fatal("invalid email accepted")
	}
	updated, err := s.ChangeEmail(u.ID, "password1234", "new@example.com")
	if err != nil || updated.Email != "new@example.com" {
		t.Fatalf("email change: %#v %v", updated, err)
	}
	if _, _, err := s.Login("profile@example.com", "password1234"); err == nil {
		t.Fatal("old email can still log in")
	}
	if err := s.ChangePassword(u.ID, "password1234", "short"); err == nil {
		t.Fatal("short password accepted")
	}
	if err := s.ChangePassword(u.ID, "password1234", "new-password-1234"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Login("new@example.com", "password1234"); err == nil {
		t.Fatal("old password can still log in")
	}
	if _, _, err := s.Login("new@example.com", "new-password-1234"); err != nil {
		t.Fatal(err)
	}
}
