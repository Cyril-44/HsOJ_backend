package auth

import (
	"context"
	"strings"
	"testing"
	"time"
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
	// 单次轮换 + 宽限窗：立即重放幂等返回同一后继，宽限窗外彻底失效。
	_, replayNext, err := s.RotateRefreshToken(refresh)
	if err != nil {
		t.Fatalf("grace-window replay should succeed: %v", err)
	}
	if replayNext == "" {
		t.Fatal("grace-window replay must return the replacement token")
	}
	s.mu.Lock()
	for k, entry := range s.rotated {
		entry.expires = time.Now().UTC().Add(-time.Second)
		s.rotated[k] = entry
	}
	s.mu.Unlock()
	if _, _, err := s.RotateRefreshToken(refresh); err == nil {
		t.Fatal("expired grace replay should fail")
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
	public, ok := s.PublicProfileByID(u.ID)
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

// TestRotateGraceWindow: cookie rotation is single-use, but a replay within
// the grace window must return the SAME replacement token (a lost refresh
// response must not strand the session as a "replayed" logout).
func TestRotateGraceWindow(t *testing.T) {
	s := New("a", "r", time.Minute, time.Hour)
	u, _, err := s.Register("grace@example.com", "password1234", "Grace")
	if err != nil {
		t.Fatal(err)
	}
	refresh := s.NewRefreshToken(u)
	first, next1, err := s.RotateRefreshToken(refresh)
	if err != nil {
		t.Fatal(err)
	}
	// Immediate replay (lost response / racing tab): same replacement token.
	second, next2, err := s.RotateRefreshToken(refresh)
	if err != nil {
		t.Fatalf("grace replay rejected: %v", err)
	}
	if next1 != next2 || first.ID != second.ID {
		t.Fatalf("grace replay must be idempotent: %q vs %q", next1[:12], next2[:12])
	}
	// The replacement itself continues the chain normally.
	if _, _, err := s.RotateRefreshToken(next1); err != nil {
		t.Fatalf("replacement token rejected: %v", err)
	}
	// After the grace window the old token is dead for good.
	s.mu.Lock()
	for k, entry := range s.rotated {
		entry.expires = time.Now().UTC().Add(-time.Second)
		s.rotated[k] = entry
	}
	s.mu.Unlock()
	if _, _, err := s.RotateRefreshToken(refresh); err == nil {
		t.Fatal("expired grace replay must be rejected")
	}
}

func TestAdminSetTags(t *testing.T) {
	s := New("a", "r", time.Minute, time.Hour)
	admin1, _, err := s.Register("admin1@example.com", "password1234", "Admin One")
	if err != nil {
		t.Fatal(err)
	}
	admin2, _, err := s.Register("admin2@example.com", "password1234", "Admin Two")
	if err != nil {
		t.Fatal(err)
	}
	member, _, err := s.Register("member-tag@example.com", "password1234", "Member")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(admin1.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(admin2.ID, "admin"); err != nil {
		t.Fatal(err)
	}

	if _, err := s.AdminSetTags(context.Background(), member.ID, admin1.ID, []string{"x"}, "nope"); err != ErrForbidden {
		t.Fatalf("non-admin must be forbidden: %v", err)
	}
	if _, err := s.AdminSetTags(context.Background(), admin1.ID, member.ID, []string{"ICPC"}, " "); err != ErrInvalidProfile {
		t.Fatalf("empty reason must fail: %v", err)
	}
	tooMany := []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"}
	if _, err := s.AdminSetTags(context.Background(), admin1.ID, member.ID, tooMany, "too many"); err != ErrInvalidProfile {
		t.Fatalf("over 10 tags must fail: %v", err)
	}
	if _, err := s.AdminSetTags(context.Background(), admin1.ID, member.ID, []string{strings.Repeat("a", 33)}, "too long"); err != ErrInvalidProfile {
		t.Fatalf("over 32 runes tag must fail: %v", err)
	}

	// Trimming & deduplication + self/peer admin editing are allowed for platform admins.
	got, err := s.AdminSetTags(context.Background(), admin1.ID, member.ID, []string{" 出题人 ", "ICPC", "出题人"}, "assign badges")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "出题人" || got[1] != "ICPC" {
		t.Fatalf("unexpected tags: %#v", got)
	}
	if _, err := s.AdminSetTags(context.Background(), admin1.ID, admin1.ID, []string{"Maintainer"}, "self badge"); err != nil {
		t.Fatalf("self tag edit must succeed: %v", err)
	}
	if _, err := s.AdminSetTags(context.Background(), admin1.ID, admin2.ID, []string{"Reviewer"}, "peer badge"); err != nil {
		t.Fatalf("peer admin tag edit must succeed: %v", err)
	}

	profile, ok := s.PublicProfileByID(member.ID)
	if !ok || len(profile.Tags) != 2 || profile.Tags[0] != "出题人" {
		t.Fatalf("public profile missing tags: %+v (%v)", profile, ok)
	}
	if tags := s.UserTags(admin1.ID); len(tags) != 1 || tags[0] != "Maintainer" {
		t.Fatalf("UserTags(admin1) = %#v", tags)
	}
	// Clear tags
	cleared, err := s.AdminSetTags(context.Background(), admin1.ID, member.ID, []string{}, "clear")
	if err != nil || len(cleared) != 0 {
		t.Fatalf("clear tags failed: %#v (%v)", cleared, err)
	}
}
