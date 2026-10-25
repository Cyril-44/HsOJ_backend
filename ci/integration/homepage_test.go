package integration

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/domain"
	"hsoj/internal/store"
)

func TestSQLHomepageEventsPersistAndRestore(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("home-a", "home-r", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	admin, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "home admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.SetRole(admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	open := func() *domain.Service {
		s := domain.NewService(accounts)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	intro := "# Persistent homepage"
	events := []domain.Countdown{{ID: uuid.New(), Name: "NOIP", Date: "2026-11-28"}}
	if _, err := open().UpdateDomainProfile(admin.ID, domain.GlobalDomainID, domain.DomainProfileInput{Description: &intro, Countdowns: &events, Reason: "homepage events"}); err != nil {
		t.Fatal(err)
	}
	read := func(want int) {
		profile, err := open().DomainProfile(uuid.Nil, domain.GlobalDomainID)
		if err != nil || profile.Description != intro || len(profile.Countdowns) != want || (want > 0 && profile.Countdowns[0] != events[0]) {
			t.Fatalf("cross-instance homepage: %+v, %v", profile, err)
		}
	}
	read(1)
	empty := []domain.Countdown{}
	if _, err := open().UpdateDomainProfile(admin.ID, domain.GlobalDomainID, domain.DomainProfileInput{Countdowns: &empty, Reason: "clear homepage events"}); err != nil {
		t.Fatal(err)
	}
	read(0)
	var change uuid.UUID
	if err := db.DB.QueryRow(`SELECT change_id FROM audit.row_history WHERE table_name='domain.domains' AND entity_id=$1 AND actor_id=$2 AND reason='clear homepage events' ORDER BY id DESC LIMIT 1`, domain.GlobalDomainID.String(), admin.ID.String()).Scan(&change); err != nil {
		t.Fatal(err)
	}
	if err := db.RollbackChange(context.Background(), change, admin.ID, "restore homepage events"); err != nil {
		t.Fatal(err)
	}
	read(1)
	var history int
	if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name='domain.domains' AND actor_id=$1`, admin.ID.String()).Scan(&history); err != nil || history != 3 {
		t.Fatalf("homepage history was not preserved: %d, %v", history, err)
	}
}
