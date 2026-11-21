package auth

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoginSettingsCompetingUpdatesUseRevisionCAS(t *testing.T) {
	service := New("access-secret", "refresh-secret", time.Minute, 30*24*time.Hour)
	user, _, err := service.Register("settings-cas@example.test", "password1234", "Settings")
	if err != nil {
		t.Fatal(err)
	}
	if err = service.SetRole(user.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	initial := service.LoginSettings()
	var successes atomic.Int32
	var wait sync.WaitGroup
	for i := 0; i < 24; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, updateErr := service.UpdateLoginSettings(user.ID, LoginSettingsInput{
				ExpectedRevision: initial.RevisionNo, PersistenceDays: 7,
				RegistrationEnabled: true, Reason: "competing settings update",
			})
			if updateErr == nil {
				successes.Add(1)
			} else if !errors.Is(updateErr, ErrSettingsConflict) {
				t.Errorf("unexpected settings error: %v", updateErr)
			}
		}()
	}
	wait.Wait()
	if successes.Load() != 1 {
		t.Fatalf("successful settings updates = %d, want 1", successes.Load())
	}
	current := service.LoginSettings()
	if current.RevisionNo != initial.RevisionNo+1 || current.PersistenceDays != 7 {
		t.Fatalf("current settings = %+v", current)
	}
}
