package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/domain"
)

func TestHomepageCountdownPermissionsAndValidation(t *testing.T) {
	s := fixServer(t)
	admin, token := fixUser(t, s, "homepage-admin@hsoj.local")
	if err := s.auth.SetRole(admin, "admin"); err != nil {
		t.Fatal(err)
	}
	user, userToken := fixUser(t, s, "homepage-user@hsoj.local")
	event := domain.Countdown{ID: uuid.New(), Name: " NOIP ", Date: "2026-11-28"}
	patch := func(access string, events []domain.Countdown) int {
		raw, _ := json.Marshal(map[string]any{"countdowns": events, "reason": "update homepage events"})
		return doJSON(t, s, http.MethodPatch, "/domains/0/profile", access, string(raw)).Code
	}
	if status := patch(token, []domain.Countdown{event}); status != http.StatusOK {
		t.Fatalf("admin save: %d", status)
	}
	if status := patch(userToken, []domain.Countdown{}); status != http.StatusForbidden {
		t.Fatalf("ordinary user changed site events: %d", status)
	}
	if status := patch("", []domain.Countdown{}); status != http.StatusUnauthorized {
		t.Fatalf("anonymous user changed site events: %d", status)
	}
	if r := doJSON(t, s, http.MethodPatch, "/domains/"+user.String()+"/profile", userToken, `{"countdowns":[]}`); r.Code != http.StatusBadRequest {
		t.Fatalf("personal profile accepted site events: %d", r.Code)
	}
	for _, invalid := range []domain.Countdown{
		{ID: event.ID, Name: "", Date: event.Date},
		{ID: event.ID, Name: "  \n ", Date: event.Date},
		{ID: event.ID, Name: strings.Repeat("题", 101), Date: event.Date},
		{ID: event.ID, Name: "NOIP", Date: "2026-02-30"},
		{ID: event.ID, Name: "NOIP", Date: "0000-01-01"},
		{ID: uuid.Nil, Name: "NOIP", Date: event.Date},
	} {
		if status := patch(token, []domain.Countdown{invalid}); status != http.StatusBadRequest {
			t.Fatalf("invalid event accepted: %+v, status=%d", invalid, status)
		}
	}
	if status := patch(token, []domain.Countdown{event, event}); status != http.StatusBadRequest {
		t.Fatal("duplicate event IDs accepted")
	}
	tooMany := make([]domain.Countdown, domain.MaxCountdowns+1)
	for i := range tooMany {
		tooMany[i] = domain.Countdown{ID: uuid.New(), Name: fmt.Sprint(i), Date: event.Date}
	}
	if status := patch(token, tooMany); status != http.StatusBadRequest {
		t.Fatal("event limit was not enforced")
	}
	// Anonymous reads work, rejected edits preserve the list, intro-only edits
	// preserve events, and an explicit empty list clears them.
	if r := doJSON(t, s, http.MethodPatch, "/domains/0/profile", token, `{"description":"Site intro"}`); r.Code != http.StatusOK {
		t.Fatal(r.Body.String())
	}
	read := doJSON(t, s, http.MethodGet, "/domains/0", "", "")
	var response struct {
		Data domain.Domain `json:"data"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &response); err != nil || read.Code != http.StatusOK || len(response.Data.Countdowns) != 1 || response.Data.Countdowns[0].Name != "NOIP" || response.Data.Description != "Site intro" {
		t.Fatalf("homepage read lost its data: %d %s", read.Code, read.Body.String())
	}
	if status := patch(token, []domain.Countdown{}); status != http.StatusOK {
		t.Fatal("could not clear site events")
	}
}
