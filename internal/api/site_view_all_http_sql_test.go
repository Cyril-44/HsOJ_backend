package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	teamModel "hsoj/internal/team"
)

func TestSiteViewAllPermissionsHTTP(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "catalog-view-all-a", JWTRefreshSecret: "catalog-view-all-r"})
	closeFixture(t, s)

	adminID, adminToken := fixUser(t, s, uuid.NewString()+"@example.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	ownerID, _ := fixUser(t, s, uuid.NewString()+"@example.test")
	viewerID, viewerToken := fixUser(t, s, uuid.NewString()+"@example.test")

	slug := "view-all-" + uuid.NewString()[:8]
	contestProblemFixture(t, s, ownerID.String(), slug, false)
	now := time.Now().UTC()
	contest, err := s.teamService.CreateContest(ownerID, teamModel.ContestInput{
		Name: "Private view-all " + uuid.NewString()[:8], StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format: teamModel.FormatFullyOpen, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}},
		AuthorizedProblemIDs: contestProblemIDs(t, s, ownerID, slug),
	})
	if err != nil {
		t.Fatal(err)
	}

	request := func(method, path string, token string, body any, want int) string {
		t.Helper()
		raw := ""
		if body != nil {
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			raw = string(encoded)
		}
		record := doJSON(t, s, method, path, token, raw)
		if record.Code != want {
			t.Fatalf("%s %s: status %d want %d: %s", method, path, record.Code, want, record.Body.String())
		}
		return record.Body.String()
	}
	change := func(allow, clear []string) {
		t.Helper()
		request(http.MethodPost, "/admin/users/permissions", adminToken, map[string]any{
			"reason":  "exercise independent read-only catalog grants",
			"updates": []any{map[string]any{"userId": viewerID, "allow": allow, "clear": clear}},
		}, http.StatusOK)
	}
	meHas := func(permission string, present bool) {
		t.Helper()
		body := request(http.MethodGet, "/auth/me", viewerToken, nil, http.StatusOK)
		var response struct {
			Data struct {
				SiteAllow []string `json:"siteAllowPermissions"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &response); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, value := range response.Data.SiteAllow {
			found = found || value == permission
		}
		if found != present {
			t.Fatalf("/auth/me siteAllowPermissions=%v, %s present=%v", response.Data.SiteAllow, permission, present)
		}
	}

	// The existing endpoint is POST; keep its HTTP method and response wiring covered.
	change([]string{"problem.view_all"}, nil)
	meHas("problem.view_all", true)
	meHas("contest.view_all", false)
	problemList := request(http.MethodGet, "/problems?q="+url.QueryEscape(slug)+"&page=1&pageSize=20", viewerToken, nil, http.StatusOK)
	if !strings.Contains(problemList, slug) {
		t.Fatalf("problem catalog omitted granted private problem %q: %s", slug, problemList)
	}
	problemOverview := request(http.MethodGet, "/problems/"+slug+"?published=true", viewerToken, nil, http.StatusOK)
	var problemResponse struct {
		Data struct {
			Permissions struct {
				Edit              bool `json:"edit"`
				AssignPermissions bool `json:"assignPermissions"`
			} `json:"permissions"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(problemOverview), &problemResponse); err != nil {
		t.Fatal(err)
	}
	if problemResponse.Data.Permissions.Edit || problemResponse.Data.Permissions.AssignPermissions {
		t.Fatalf("problem.view_all granted edit or ACL management: %s", problemOverview)
	}
	contestList := request(http.MethodGet, "/contests?q="+url.QueryEscape(contest.Name)+"&page=1&pageSize=20", viewerToken, nil, http.StatusOK)
	if strings.Contains(contestList, contest.ID.String()) {
		t.Fatalf("problem.view_all exposed private contest %s: %s", contest.ID, contestList)
	}
	request(http.MethodGet, "/contests/"+contest.ID.String(), viewerToken, nil, http.StatusNotFound)

	change([]string{"contest.view_all"}, nil)
	meHas("problem.view_all", true)
	meHas("contest.view_all", true)
	contestList = request(http.MethodGet, "/contests?q="+url.QueryEscape(contest.Name)+"&page=1&pageSize=20", viewerToken, nil, http.StatusOK)
	if !strings.Contains(contestList, contest.ID.String()) {
		t.Fatalf("contest catalog omitted granted private contest %s: %s", contest.ID, contestList)
	}
	request(http.MethodGet, "/contests/"+contest.ID.String(), viewerToken, nil, http.StatusOK)

	// Clearing the problem grant leaves contest catalog access intact, while the
	// contest grant does not become an ordinary problem grant or submit privilege.
	change(nil, []string{"problem.view_all"})
	meHas("problem.view_all", false)
	meHas("contest.view_all", true)
	problemList = request(http.MethodGet, "/problems?q="+url.QueryEscape(slug)+"&page=1&pageSize=20", viewerToken, nil, http.StatusOK)
	if strings.Contains(problemList, slug) {
		t.Fatalf("contest.view_all exposed private problem %q: %s", slug, problemList)
	}
	request(http.MethodGet, "/problems/"+slug+"?published=true", viewerToken, nil, http.StatusNotFound)
	overview := request(http.MethodGet, "/contests/"+contest.ID.String(), viewerToken, nil, http.StatusOK)
	var contestResponse struct {
		Data struct {
			Problems    []any `json:"problems"`
			Permissions struct {
				AssignPermissions bool `json:"assignPermissions"`
				Manage            bool `json:"manage"`
				ReadProblems      bool `json:"readProblems"`
				Submit            bool `json:"submit"`
				Scoreboard        bool `json:"scoreboard"`
			} `json:"permissions"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(overview), &contestResponse); err != nil {
		t.Fatal(err)
	}
	permissions := contestResponse.Data.Permissions
	if len(contestResponse.Data.Problems) != 0 || permissions.AssignPermissions || permissions.Manage || permissions.ReadProblems || permissions.Submit || permissions.Scoreboard {
		t.Fatalf("contest.view_all exposed contest problem access or privileges: %s", overview)
	}
	request(http.MethodGet, "/contests/"+contest.ID.String()+"/problems/A", viewerToken, nil, http.StatusNotFound)

	change(nil, []string{"contest.view_all"})
	meHas("contest.view_all", false)
	request(http.MethodGet, "/contests/"+contest.ID.String(), viewerToken, nil, http.StatusNotFound)
}
