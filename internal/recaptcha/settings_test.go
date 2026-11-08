package recaptcha

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestSettingsRestoreAndConflictPreserveHistory(t *testing.T) {
	s := New(nil)
	ctx := context.Background()
	actor := uuid.New()
	flags := Defaults()
	flags["login"] = false
	first, err := s.Update(ctx, actor, flags, 0, "disable login checkbox", nil)
	if err != nil {
		t.Fatal(err)
	}
	flags["login"] = true
	current, _ := s.Current(ctx)
	if current.Enabled["login"] {
		t.Fatal("caller mutated stored revision")
	}
	if _, err = s.Update(ctx, actor, flags, 0, "stale save", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale save: %v", err)
	}
	h, _ := s.History(ctx)
	if len(h) != 2 || !h[1].Enabled["login"] {
		t.Fatalf("initial policy lost: %+v", h)
	}
	restored, err := s.Update(ctx, actor, nil, first.RevisionNo, "restore initial", &h[1].ID)
	if err != nil || !restored.Enabled["login"] {
		t.Fatalf("restore: %+v %v", restored, err)
	}
	h, _ = s.History(ctx)
	if len(h) != 3 || h[1].Enabled["login"] || restored.ID == h[2].ID {
		t.Fatal("restore rewrote history")
	}
}
func TestCatalogIsUnambiguousAndKeepsExemptions(t *testing.T) {
	for _, tc := range []struct {
		method, path, id string
		enabled          bool
	}{
		{"POST", "/auth/login", "login", true}, {"POST", "/auth/register", "register", true},
		{"GET", "/problems/p/files", "resource_list", true}, {"POST", "/problems/p/files", "problem_files", true},
		{"POST", "/problems/p/rejudge", "submission_rejudge", true}, {"POST", "/problems/p/ide/run", "ide_run", false},
		{"DELETE", "/pastes/p", "paste_write", true},
		{"POST", "/admin/trash/pastes/p/restore", "trash_restore", true},
		{"GET", "/admin/logs", "admin_read", false}, {"PUT", "/admin/recaptcha", "recaptcha_settings", true},
		{"GET", "/files/f/raw", "file_download", true}, {"GET", "/auth/me", "", false},
		{"POST", "/auth/refresh", "", false}, {"GET", "/domains/0", "", false},
		{"GET", "/submissions/s/events", "", false}, {"GET", "/domains/d/me", "", false},
	} {
		o := Match(tc.method, tc.path)
		if tc.id == "" {
			if o != nil {
				t.Fatalf("exempt: %s", tc.path)
			}
			continue
		}
		if o == nil || o.ID != tc.id || o.DefaultEnabled != tc.enabled {
			t.Fatalf("%s => %+v", tc.path, o)
		}
	}
	ids := map[string]bool{}
	for _, o := range Catalog {
		if ids[o.ID] {
			t.Fatal("duplicate operation")
		}
		ids[o.ID] = true
	}
	if len(Groups) != 9 {
		t.Fatal("expected nine categories")
	}
}
