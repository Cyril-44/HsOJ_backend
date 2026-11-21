package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

func TestHomepageCountdownPermissionsAndValidation(t *testing.T) {
	s := fixServer(t)
	admin, token := fixUser(t, s, "homepage-admin@hsoj.local")
	if err := s.auth.SetRole(admin, "admin"); err != nil {
		t.Fatal(err)
	}
	user, userToken := fixUser(t, s, "homepage-user@hsoj.local")
	event := teamModel.Countdown{ID: uuid.New(), Name: " NOIP ", Date: "2026-11-28"}
	patch := func(access string, events []teamModel.Countdown) int {
		raw, _ := json.Marshal(map[string]any{"countdowns": events, "reason": "update homepage events"})
		return doJSON(t, s, http.MethodPatch, "/admin/site-pages/home", access, string(raw)).Code
	}
	if status := patch(token, []teamModel.Countdown{event}); status != http.StatusOK {
		t.Fatalf("admin save: %d", status)
	}
	if status := patch(userToken, []teamModel.Countdown{}); status != http.StatusForbidden {
		t.Fatalf("ordinary user changed site events: %d", status)
	}
	if status := patch("", []teamModel.Countdown{}); status != http.StatusUnauthorized {
		t.Fatalf("anonymous user changed site events: %d", status)
	}
	if r := doJSON(t, s, http.MethodPatch, "/teams/"+user.String()+"/profile", userToken, `{"countdowns":[]}`); r.Code != http.StatusBadRequest {
		t.Fatalf("personal profile accepted site events: %d", r.Code)
	}
	for _, invalid := range []teamModel.Countdown{
		{ID: event.ID, Name: "", Date: event.Date},
		{ID: event.ID, Name: "  \n ", Date: event.Date},
		{ID: event.ID, Name: strings.Repeat("题", 101), Date: event.Date},
		{ID: event.ID, Name: "NOIP", Date: "2026-02-30"},
		{ID: event.ID, Name: "NOIP", Date: "0000-01-01"},
		{ID: uuid.Nil, Name: "NOIP", Date: event.Date},
	} {
		if status := patch(token, []teamModel.Countdown{invalid}); status != http.StatusBadRequest {
			t.Fatalf("invalid event accepted: %+v, status=%d", invalid, status)
		}
	}
	if status := patch(token, []teamModel.Countdown{event, event}); status != http.StatusBadRequest {
		t.Fatal("duplicate event IDs accepted")
	}
	tooMany := make([]teamModel.Countdown, teamModel.MaxCountdowns+1)
	for i := range tooMany {
		tooMany[i] = teamModel.Countdown{ID: uuid.New(), Name: fmt.Sprint(i), Date: event.Date}
	}
	if status := patch(token, tooMany); status != http.StatusBadRequest {
		t.Fatal("event limit was not enforced")
	}
	// Anonymous reads work, rejected edits preserve the list, intro-only edits
	// preserve events, and an explicit empty list clears them.
	if r := doJSON(t, s, http.MethodPatch, "/admin/site-pages/home", token, `{"description":"Site intro","reason":"intro update"}`); r.Code != http.StatusOK {
		t.Fatal(r.Body.String())
	}
	read := doJSON(t, s, http.MethodGet, "/site-pages/home", "", "")
	var response struct {
		Data teamModel.SiteHomepage `json:"data"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &response); err != nil || read.Code != http.StatusOK || len(response.Data.Countdowns) != 1 || response.Data.Countdowns[0].Name != "NOIP" || response.Data.Description != "Site intro" {
		t.Fatalf("homepage read lost its data: %d %s", read.Code, read.Body.String())
	}
	if status := patch(token, []teamModel.Countdown{}); status != http.StatusOK {
		t.Fatal("could not clear site events")
	}
}
