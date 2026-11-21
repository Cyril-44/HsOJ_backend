package recaptcha

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	contract "hsoj/api"
)

func TestSettingsCASChangesOneCurrentValue(t *testing.T) {
	service := New(nil)
	ctx := context.Background()
	actor := uuid.New()
	initial, err := service.Current(ctx)
	if err != nil || initial.RevisionNo != 1 {
		t.Fatalf("initial settings: %+v, %v", initial, err)
	}
	enabled := Defaults()
	var selected string
	for id := range enabled {
		selected = id
		break
	}
	if selected == "" {
		t.Fatal("catalog has no CAPTCHA operations")
	}
	enabled[selected] = false
	first, err := service.Update(ctx, actor, enabled, initial.RevisionNo, "disable one operation")
	if err != nil {
		t.Fatal(err)
	}
	enabled[selected] = true
	current, err := service.Current(ctx)
	if err != nil || current.Enabled[selected] {
		t.Fatalf("caller mutated current value: %+v, %v", current, err)
	}
	if current.RevisionNo != 2 {
		t.Fatalf("first update revision = %d, want 2", current.RevisionNo)
	}
	if _, err = service.Update(ctx, actor, Defaults(), initial.RevisionNo, "stale save"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale save: %v", err)
	}
	current.Enabled[selected] = true
	second, err := service.Update(ctx, actor, current.Enabled, current.RevisionNo, "enable operation")
	if err != nil || second.RevisionNo != 3 || !second.Enabled[selected] || second.ID == first.ID {
		t.Fatalf("second update: %+v, %v", second, err)
	}
	actual, err := service.Current(ctx)
	if err != nil || actual.RevisionNo != 3 || !actual.Enabled[selected] {
		t.Fatalf("current value not replaced: %+v, %v", actual, err)
	}
}

func TestLegacyPolicyProjectsByLegacyCaptchaID(t *testing.T) {
	var legacyID string
	for _, operation := range contract.Catalog() {
		if operation.Captcha != nil && operation.LegacyCaptchaID != "" {
			legacyID = operation.LegacyCaptchaID
			break
		}
	}
	if legacyID == "" {
		t.Fatal("catalog has no legacy CAPTCHA mapping")
	}
	got := normalizeEnabled(map[string]bool{legacyID: false, "retired_operation": true})
	if len(got) != len(Defaults()) {
		t.Fatalf("projected %d operation settings, want %d", len(got), len(Defaults()))
	}
	for _, operation := range contract.Catalog() {
		if operation.Captcha == nil {
			continue
		}
		want := operation.Captcha.DefaultEnabled
		if operation.LegacyCaptchaID == legacyID {
			want = false
		}
		if got[operation.OperationID] != want {
			t.Fatalf("%s selected %v, want %v", operation.OperationID, got[operation.OperationID], want)
		}
	}
	if _, exists := got["retired_operation"]; exists {
		t.Fatal("retired operation remains in current policy")
	}
}

func TestSettingsRejectNonOperationSelections(t *testing.T) {
	service := New(nil)
	selections := Defaults()
	selections["wildcard"] = true
	if _, err := service.Update(context.Background(), uuid.New(), selections, 0, "invalid"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown operation was accepted: %v", err)
	}
}

func TestSettingsCompetingCASWritesHaveOneWinner(t *testing.T) {
	service := New(nil)
	current, err := service.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	selections := Defaults()
	var successes atomic.Int32
	var wait sync.WaitGroup
	for i := 0; i < 24; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, updateErr := service.Update(context.Background(), uuid.New(), selections, current.RevisionNo, "competing policy update")
			if updateErr == nil {
				successes.Add(1)
			} else if !errors.Is(updateErr, ErrConflict) {
				t.Errorf("unexpected update error: %v", updateErr)
			}
		}()
	}
	wait.Wait()
	if successes.Load() != 1 {
		t.Fatalf("successful CAS writes = %d, want 1", successes.Load())
	}
	updated, err := service.Current(context.Background())
	if err != nil || updated.RevisionNo != current.RevisionNo+1 {
		t.Fatalf("final settings: %+v, %v", updated, err)
	}
}
