package integration

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/store"
)

func TestSQLAccountsSessionsAndSettingsAcrossInstances(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	const accessSecret = "isolated-sql-access-secret-32-bytes"
	const refreshSecret = "isolated-sql-refresh-secret-32-bytes"
	if _, err := db.DB.Exec(`DELETE FROM auth.login_settings`); err != nil {
		t.Fatal(err)
	}
	open := func() *auth.Service {
		s := auth.New(accessSecret, refreshSecret, time.Minute, 30*24*time.Hour)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	assertSingleLoginSettingsRow := func() {
		t.Helper()
		var count int
		if err := db.DB.QueryRow(`SELECT count(*) FROM auth.login_settings`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("login settings rows=%d, want one current row", count)
		}
	}
	const startupCount = 8
	startupErrors := make(chan error, startupCount)
	var startup sync.WaitGroup
	for i := 0; i < startupCount; i++ {
		startup.Add(1)
		go func() {
			defer startup.Done()
			service := auth.New(accessSecret, refreshSecret, time.Minute, 30*24*time.Hour)
			startupErrors <- service.UseDatabase(db.DB)
		}()
	}
	startup.Wait()
	close(startupErrors)
	for err := range startupErrors {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertSingleLoginSettingsRow()
	first := open()
	second := open()
	u, _, err := first.Register(uuid.NewString()+"@example.com", "test-password-123", "SQL owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := second.Login(u.Email, "test-password-123"); err != nil {
		t.Fatalf("other instance cannot see committed account: %v", err)
	}
	if err := first.SetRole(u.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if !second.IsAdmin(u.ID) {
		t.Fatal("role change hidden in a service cache")
	}
	original := first.LoginSettings()
	if original.PersistenceDays != 30 {
		t.Fatalf("default=%d", original.PersistenceDays)
	}
	if _, err := first.UpdateLoginSettings(u.ID, auth.LoginSettingsInput{ExpectedRevision: original.RevisionNo, PersistenceDays: 7, RegistrationEnabled: true, Reason: "integration settings"}); err != nil {
		t.Fatal(err)
	}
	assertSingleLoginSettingsRow()
	if second.RefreshTTL() != 7*24*time.Hour {
		t.Fatal("settings hidden in a service cache")
	}
	token := first.NewRefreshToken(u)
	changedKey := auth.New(accessSecret, "different-sql-refresh-secret-32-bytes", time.Minute, 30*24*time.Hour)
	if err := changedKey.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	if settings := changedKey.LoginSettings(); settings.PersistenceDays != 7 {
		t.Fatalf("reopening at revision %d reset current settings: %+v", settings.RevisionNo, settings)
	}
	assertSingleLoginSettingsRow()
	const concurrentOpenCount = 8
	openErrors := make(chan error, concurrentOpenCount)
	var openWait sync.WaitGroup
	for i := 0; i < concurrentOpenCount; i++ {
		openWait.Add(1)
		go func() {
			defer openWait.Done()
			service := auth.New(accessSecret, refreshSecret, time.Minute, 30*24*time.Hour)
			openErrors <- service.UseDatabase(db.DB)
		}()
	}
	openWait.Wait()
	close(openErrors)
	for err := range openErrors {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertSingleLoginSettingsRow()
	if _, _, err := changedKey.RotateRefreshToken(token); err == nil {
		t.Fatal("a changed refresh secret must reject old credentials")
	}
	// Reopening with the original fixed secrets must still rotate the committed
	// session, including after another instance rejected it with a different key.
	var wg sync.WaitGroup
	tokens := make([]string, 8)
	errs := make([]error, 8)
	for i := range tokens {
		wg.Add(1)
		go func(i int) { defer wg.Done(); _, tokens[i], errs[i] = open().RotateRefreshToken(token) }(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil || tokens[i] != tokens[0] {
			t.Fatalf("concurrent rotation diverged: i=%d err=%v", i, err)
		}
	}
	var sealed []byte
	if err := db.DB.QueryRow(`SELECT successor_token FROM auth.sessions WHERE successor_token IS NOT NULL LIMIT 1`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if string(sealed) == tokens[0] {
		t.Fatal("raw refresh bearer credential stored in database")
	}
	second.RevokeRefreshToken(token)
	for _, old := range []string{token, tokens[0]} {
		if _, _, err := open().RotateRefreshToken(old); err == nil {
			t.Fatal("logout left replayable session")
		}
	}
	newToken := first.NewRefreshToken(u)
	if err := first.ChangePassword(u.ID, "test-password-123", "changed-password-123"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := second.Login(u.Email, "test-password-123"); err == nil {
		t.Fatal("password update lost")
	}
	if _, _, err := second.RotateRefreshToken(newToken); err == nil {
		t.Fatal("password update left a live session")
	}
	name := "SQL profile"
	if _, err := first.UpdateProfile(u.ID, auth.ProfileInput{DisplayName: &name, Reason: "profile test"}); err != nil {
		t.Fatal(err)
	}
	profile, ok := second.PublicProfileByID(u.ID)
	if !ok || profile.DisplayName != name {
		t.Fatal("profile update lost")
	}
	history, ok := second.ProfileHistory(u.ID)
	if !ok || len(history) != 2 {
		t.Fatal("profile history lost")
	}
	if _, err := second.RestoreProfile(u.ID, history[0].ID, "restore profile"); err != nil {
		t.Fatal(err)
	}
	if history, ok := first.ProfileHistory(u.ID); !ok || len(history) != 3 {
		t.Fatal("restore rewrote history")
	}
	currentSettings := second.LoginSettings()
	if _, err := second.UpdateLoginSettings(u.ID, auth.LoginSettingsInput{ExpectedRevision: currentSettings.RevisionNo, PersistenceDays: original.PersistenceDays, RegistrationEnabled: original.RegistrationEnabled, Reason: "restore default"}); err != nil {
		t.Fatal(err)
	}
	if first.RefreshTTL() != 30*24*time.Hour || first.LoginSettings().RevisionNo != currentSettings.RevisionNo+1 {
		t.Fatal("current settings update was not visible across service instances")
	}
	if err := second.SetActive(u.ID, false); err != nil {
		t.Fatal(err)
	}
	checkDirectoryStatus := func(wantActive bool) {
		t.Helper()
		page := first.PublicUsers("SQL owner", "", 100)
		for _, item := range page.Items {
			if item.ID == u.ID {
				if item.IsActive != wantActive {
					t.Fatalf("directory status=%v, want %v", item.IsActive, wantActive)
				}
				return
			}
		}
		t.Fatal("account missing from filtered directory")
	}
	checkDirectoryStatus(false)
	if _, _, err := first.Login(u.Email, "changed-password-123"); err == nil {
		t.Fatal("suspended account logged in")
	}
	if err := second.SetActive(u.ID, true); err != nil {
		t.Fatal(err)
	}
	checkDirectoryStatus(true)
}
