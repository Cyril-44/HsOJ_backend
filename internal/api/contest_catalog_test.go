package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	teamModel "hsoj/internal/team"
)

func TestContestCatalogObserverCannotReadContestCapabilities(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	closeFixture(t, s)
	admin, _, err := s.auth.Register("contest-catalog-admin@hsoj.local", "password1234", "Admin")
	if err != nil {
		t.Fatal(err)
	}
	owner, ownerToken := fixUser(t, s, "contest-catalog-owner@hsoj.local")
	observer, observerToken := fixUser(t, s, "contest-catalog-observer@hsoj.local")
	if err := s.auth.SetRole(observer, "moderator"); err != nil {
		t.Fatal(err)
	}
	contestProblemFixture(t, s, owner.String(), "contest-catalog-private-problem", false)
	now := time.Now().UTC()
	payload := `{"name":"Private Cup","startsAt":"` + now.Add(-time.Hour).Format(time.RFC3339) + `","endsAt":"` + now.Add(time.Hour).Format(time.RFC3339) + `","format":"fully_open","problems":[{"label":"A","problemSlug":"contest-catalog-private-problem","points":100}]}`
	created := doJSON(t, s, http.MethodPost, "/contests", ownerToken, payload)
	if created.Code != http.StatusCreated {
		t.Fatalf("create contest: %d %s", created.Code, created.Body.String())
	}
	var result struct {
		Data teamModel.Contest `json:"data"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	base := "/contests/" + result.Data.ID.String()
	if list := doJSON(t, s, http.MethodGet, "/contests", observerToken, ""); list.Code != http.StatusOK || strings.Contains(list.Body.String(), result.Data.ID.String()) {
		t.Fatalf("private contest listed without grant: %d %s", list.Code, list.Body.String())
	}
	if detail := doJSON(t, s, http.MethodGet, base, observerToken, ""); detail.Code != http.StatusNotFound {
		t.Fatalf("private contest detail allowed without grant: %d %s", detail.Code, detail.Body.String())
	}

	if _, err = s.teamService.BatchUpdatePermissions(admin.ID, uuid.Nil, "site", []teamModel.BatchPermissionUpdate{{UserID: observer, Allow: []string{"contest.view_all"}}}, "grant contest catalog"); err != nil {
		t.Fatal(err)
	}
	list := doJSON(t, s, http.MethodGet, "/contests", observerToken, "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), result.Data.ID.String()) || strings.Contains(list.Body.String(), "contest-catalog-private-problem") {
		t.Fatalf("catalog listing did not safely expose contest metadata: %d %s", list.Code, list.Body.String())
	}
	detail := doJSON(t, s, http.MethodGet, base, observerToken, "")
	if detail.Code != http.StatusOK || strings.Contains(detail.Body.String(), "contest-catalog-private-problem") || !strings.Contains(detail.Body.String(), `"problems":[]`) {
		t.Fatalf("catalog overview exposed linked problems: %d %s", detail.Code, detail.Body.String())
	}
	for _, permission := range []string{`"manage":true`, `"readProblems":true`, `"submit":true`, `"scoreboard":true`} {
		if strings.Contains(detail.Body.String(), permission) {
			t.Fatalf("catalog overview exposed %s: %s", permission, detail.Body.String())
		}
	}
	if problem := doJSON(t, s, http.MethodGet, "/problems/contest-catalog-private-problem", observerToken, ""); problem.Code != http.StatusNotFound {
		t.Fatalf("catalog grant exposed private problem: %d %s", problem.Code, problem.Body.String())
	}
	if linked := doJSON(t, s, http.MethodGet, base+"/problems/A", observerToken, ""); linked.Code != http.StatusNotFound || !strings.Contains(linked.Body.String(), "contest not found") {
		t.Fatalf("catalog grant exposed contest problem or route was not handled: %d %s", linked.Code, linked.Body.String())
	}
	if submit := doJSON(t, s, http.MethodPost, base+"/submit", observerToken, `{"problemLabel":"A","language":"python/3","source":"print(2)"}`); submit.Code != http.StatusNotFound || !strings.Contains(submit.Body.String(), "team resource not found") {
		t.Fatalf("catalog grant enabled submission or route was not handled: %d %s", submit.Code, submit.Body.String())
	}

	if _, err = s.teamService.BatchUpdatePermissions(admin.ID, uuid.Nil, "site", []teamModel.BatchPermissionUpdate{{UserID: observer, Clear: []string{"contest.view_all"}}}, "revoke contest catalog"); err != nil {
		t.Fatal(err)
	}
	if list := doJSON(t, s, http.MethodGet, "/contests", observerToken, ""); list.Code != http.StatusOK || strings.Contains(list.Body.String(), result.Data.ID.String()) {
		t.Fatalf("revoked contest remained listed: %d %s", list.Code, list.Body.String())
	}
	if detail := doJSON(t, s, http.MethodGet, base, observerToken, ""); detail.Code != http.StatusNotFound {
		t.Fatalf("revoked contest detail remained visible: %d %s", detail.Code, detail.Body.String())
	}
	if _, err = s.teamService.BatchUpdatePermissions(admin.ID, uuid.Nil, "site", []teamModel.BatchPermissionUpdate{{UserID: observer, Allow: []string{"contest.view_all"}}}, "restore contest catalog for deletion check"); err != nil {
		t.Fatal(err)
	}
	if err = s.teamService.DeleteContest(owner, result.Data.ID, "remove private contest fixture"); err != nil {
		t.Fatal(err)
	}
	if list := doJSON(t, s, http.MethodGet, "/contests", observerToken, ""); list.Code != http.StatusOK || strings.Contains(list.Body.String(), result.Data.ID.String()) {
		t.Fatalf("deleted contest remained listed to catalog observer: %d %s", list.Code, list.Body.String())
	}
	if detail := doJSON(t, s, http.MethodGet, base, observerToken, ""); detail.Code != http.StatusNotFound {
		t.Fatalf("deleted contest detail remained visible to catalog observer: %d %s", detail.Code, detail.Body.String())
	}
}
