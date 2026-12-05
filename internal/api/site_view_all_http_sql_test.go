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

func TestModeratorSiteManageAllPermissionsHTTP(t *testing.T) {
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
	moderatorID, moderatorToken := fixUser(t, s, uuid.NewString()+"@example.test")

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
	change := func(allow, clear []string, want int) {
		t.Helper()
		request(http.MethodPost, "/admin/users/permissions", adminToken, map[string]any{
			"reason":  "exercise moderator read-only catalog grants",
			"updates": []any{map[string]any{"userId": moderatorID, "allow": allow, "clear": clear}},
		}, want)
	}
	meHas := func(permission string, present bool) {
		t.Helper()
		body := request(http.MethodGet, "/auth/me", moderatorToken, nil, http.StatusOK)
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

	// Site catalog grants belong to moderators; ordinary account updates reject them.
	change([]string{"problem.view_all"}, nil, http.StatusBadRequest)
	if err := s.auth.SetRole(moderatorID, "moderator"); err != nil {
		t.Fatal(err)
	}
	// Resource-specific site grants are management rights, not view-only grants.
	change([]string{"problem.manage_all"}, nil, http.StatusOK)
	meHas("problem.manage_all", true)
	meHas("contest.manage_all", false)
	problemList := request(http.MethodGet, "/problems?q="+url.QueryEscape(slug)+"&page=1&pageSize=20", moderatorToken, nil, http.StatusOK)
	if !strings.Contains(problemList, slug) {
		t.Fatalf("problem catalog omitted granted private problem %q: %s", slug, problemList)
	}
	problemOverview := request(http.MethodGet, "/problems/"+slug+"?published=true", moderatorToken, nil, http.StatusOK)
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
	if !problemResponse.Data.Permissions.Edit || !problemResponse.Data.Permissions.AssignPermissions {
		t.Fatalf("problem.manage_all did not grant full problem management: %s", problemOverview)
	}
	contestList := request(http.MethodGet, "/contests?q="+url.QueryEscape(contest.Name)+"&page=1&pageSize=20", moderatorToken, nil, http.StatusOK)
	if strings.Contains(contestList, contest.ID.String()) {
		t.Fatalf("problem.manage_all exposed private contest %s: %s", contest.ID, contestList)
	}
	request(http.MethodGet, "/contests/"+contest.ID.String(), moderatorToken, nil, http.StatusNotFound)

	change([]string{"contest.manage_all"}, nil, http.StatusOK)
	meHas("problem.manage_all", true)
	meHas("contest.manage_all", true)
	contestList = request(http.MethodGet, "/contests?q="+url.QueryEscape(contest.Name)+"&page=1&pageSize=20", moderatorToken, nil, http.StatusOK)
	if !strings.Contains(contestList, contest.ID.String()) {
		t.Fatalf("contest catalog omitted granted private contest %s: %s", contest.ID, contestList)
	}
	request(http.MethodGet, "/contests/"+contest.ID.String(), moderatorToken, nil, http.StatusOK)

	// Grants remain visible as stored overrides across role changes, but are
	// effective only while the account remains an active Moderator.
	if err := s.auth.SetRole(moderatorID, "user"); err != nil {
		t.Fatal(err)
	}
	meHas("problem.manage_all", true)
	meHas("contest.manage_all", true)
	request(http.MethodGet, "/problems/"+slug+"?published=true", moderatorToken, nil, http.StatusNotFound)
	request(http.MethodGet, "/contests/"+contest.ID.String(), moderatorToken, nil, http.StatusNotFound)
	if err := s.auth.SetRole(moderatorID, "moderator"); err != nil {
		t.Fatal(err)
	}
	request(http.MethodGet, "/problems/"+slug+"?published=true", moderatorToken, nil, http.StatusOK)
	request(http.MethodGet, "/contests/"+contest.ID.String(), moderatorToken, nil, http.StatusOK)

	// Clearing the problem grant leaves contest catalog access intact, while the
	// contest grant does not become an ordinary problem grant or submit privilege.
	change(nil, []string{"problem.manage_all"}, http.StatusOK)
	meHas("problem.manage_all", false)
	meHas("contest.manage_all", true)
	problemList = request(http.MethodGet, "/problems?q="+url.QueryEscape(slug)+"&page=1&pageSize=20", moderatorToken, nil, http.StatusOK)
	if strings.Contains(problemList, slug) {
		t.Fatalf("contest.manage_all exposed private problem %q: %s", slug, problemList)
	}
	request(http.MethodGet, "/problems/"+slug+"?published=true", moderatorToken, nil, http.StatusNotFound)
	overview := request(http.MethodGet, "/contests/"+contest.ID.String(), moderatorToken, nil, http.StatusOK)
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
	if len(contestResponse.Data.Problems) == 0 || !permissions.AssignPermissions || !permissions.Manage || !permissions.ReadProblems || !permissions.Submit || !permissions.Scoreboard {
		t.Fatalf("contest.manage_all did not provide full contest management projection: %s", overview)
	}
	request(http.MethodGet, "/contests/"+contest.ID.String()+"/problems/A", moderatorToken, nil, http.StatusOK)

	change(nil, []string{"contest.manage_all"}, http.StatusOK)
	meHas("contest.manage_all", false)
	request(http.MethodGet, "/contests/"+contest.ID.String(), moderatorToken, nil, http.StatusNotFound)
}
