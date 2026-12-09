package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	teamModel "hsoj/internal/team"
)

func TestSQLContestBatchTerminationHTTPRoute(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	if (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || !strings.HasPrefix(database, "hsoj_ci_") {
		t.Skipf("refusing non-disposable database %q", database)
	}

	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "contest-batch-termination-http-a", JWTRefreshSecret: "contest-batch-termination-http-r"})
	closeFixture(t, s)
	// Consume first-user admin bootstrap so all actors below have explicit roles.
	fixUser(t, s, "termination-bootstrap-"+uuid.NewString()+"@example.test")
	ownerID, _ := fixUser(t, s, "termination-owner-"+uuid.NewString()+"@example.test")
	adminID, adminToken := fixUser(t, s, "termination-admin-"+uuid.NewString()+"@example.test")
	observerID, observerToken := fixUser(t, s, "termination-observer-"+uuid.NewString()+"@example.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.auth.SetRole(observerID, "moderator"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	slug := "termination-route-" + uuid.NewString()[:8]
	contestProblemFixture(t, s, ownerID.String(), slug, true)
	problemDetail, err := s.problemService.Problem(ownerID, slug)
	if err != nil {
		t.Fatal(err)
	}
	contest, err := s.teamService.CreateContest(ownerID, teamModel.ContestInput{
		Name:     "termination route fixture " + uuid.NewString()[:8],
		StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: teamModel.FormatFullyOpen,
		Problems:             []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}},
		AuthorizedProblemIDs: map[string]uuid.UUID{slug: problemDetail.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	batchID := uuid.New()
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.contest_batches(id,contest_id,owner_id,created_at,status,total_solutions,total_contestants,total_problems,skipped_count,problem_labels) VALUES($1,$2,$3,$4,'preparing',0,0,0,0,'[]'::jsonb)`, batchID, contest.ID.String(), ownerID, now); err != nil {
		t.Fatal(err)
	}
	path := "/contests/" + contest.ID.String() + "/batches/" + batchID.String() + "/terminate"
	request := func(token, reason string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"reason": reason})
		return doJSON(t, s, http.MethodPost, path, token, string(body))
	}

	if denied := request(observerToken, "review requested stop"); denied.Code != http.StatusForbidden && denied.Code != http.StatusNotFound {
		t.Fatalf("global observer without contest management terminated batch: %d %s", denied.Code, denied.Body.String())
	} else {
		t.Logf("global observer termination status: %d", denied.Code)
	}
	response := request(adminToken, "  administrator stopped preparation  ")
	if response.Code != http.StatusOK {
		t.Fatalf("administrator termination: %d %s", response.Code, response.Body.String())
	}
	t.Logf("administrator termination status: %d", response.Code)
	var envelope struct {
		Data struct {
			Status       string     `json:"status"`
			TerminatedAt *time.Time `json:"terminatedAt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Data.Status != "terminated" || envelope.Data.TerminatedAt == nil {
		t.Fatalf("termination response=%+v", envelope.Data)
	}
	var status string
	var terminatedAt *time.Time
	if err := s.stateStore.DB.QueryRow(`SELECT status,terminated_at FROM judge.contest_batches WHERE id=$1`, batchID).Scan(&status, &terminatedAt); err != nil {
		t.Fatal(err)
	}
	if status != "terminated" || terminatedAt == nil {
		t.Fatalf("persisted status=%q terminated_at=%v", status, terminatedAt)
	}
	if replay := request(adminToken, "replay request"); replay.Code != http.StatusOK {
		t.Fatalf("termination replay: %d %s", replay.Code, replay.Body.String())
	} else {
		t.Logf("termination replay status: %d", replay.Code)
	}
}
