package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	teamModel "hsoj/internal/team"
)

func TestSQLTeamContestSubmissionDoesNotBlockAPI(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "fixture-a", JWTRefreshSecret: "fixture-r"})
	closeFixture(t, s)
	owner, token := fixUser(t, s, uuid.NewString()+"@example.test")
	team, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{Name: "Team submit fixture", IsPublic: true, JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	slug := "captcha-" + uuid.NewString()[:8]
	contestProblemFixture(t, s, owner.String(), slug, false)
	now := time.Now().UTC()
	contest, err := s.teamService.CreateContest(owner, teamModel.ContestInput{TeamID: team.ID, Name: "SQL team contest", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: teamModel.FormatCSP, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}}, AuthorizedProblemIDs: contestProblemIDs(t, s, owner, slug)})
	if err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"success":true,"action":"contest_submission","score":0.9,"hostname":"example.com"}`)
	}))
	defer provider.Close()
	s.cfg.RecaptchaEnabled = true
	s.cfg.RecaptchaV3SecretKey = "fixture-secret"
	s.cfg.RecaptchaVerifyURL = provider.URL
	s.cfg.RecaptchaV3MinScore = .5
	handler := s.Router()
	req := httptest.NewRequest("POST", "/contests/"+contest.ID.String()+"/submit", strings.NewReader(`{"problemLabel":"A","language":"python/3","source":"print(2)"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Recaptcha-Token", "local-fixture-token")
	req.Header.Set("Idempotency-Key", uuid.NewString())
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { handler.ServeHTTP(recorder, req); close(done) }()
	select {
	case <-done:
		if recorder.Code != 202 {
			t.Fatalf("submit: %d %s", recorder.Code, recorder.Body.String())
		}
	case <-time.After(5 * time.Second):
		stack := make([]byte, 1<<20)
		n := runtime.Stack(stack, true)
		t.Fatalf("team submission blocked after captcha\n%s", stack[:n])
	}
	s.stateStore.DB.SetMaxOpenConns(4)
	start := make(chan struct{})
	var parallel sync.WaitGroup
	for i := 0; i < 12; i++ {
		parallel.Add(1)
		go func() {
			defer parallel.Done()
			<-start
			r := httptest.NewRequest("POST", "/contests/"+contest.ID.String()+"/submit", strings.NewReader(`{"problemLabel":"A","language":"python/3","source":"print(2)"}`))
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("X-Recaptcha-Token", "local-fixture-token")
			r.Header.Set("Idempotency-Key", uuid.NewString())
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != 202 {
				t.Errorf("concurrent submit: %d %s", w.Code, w.Body.String())
			}
		}()
	}
	close(start)
	finished := make(chan struct{})
	go func() { parallel.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(8 * time.Second):
		stack := make([]byte, 1<<20)
		n := runtime.Stack(stack, true)
		t.Fatalf("concurrent submissions exhausted database pool\n%s", stack[:n])
	}

	// Concurrent permission and scoreboard reads must not acquire a second pool
	// connection while each read transaction already holds one.
	var reads sync.WaitGroup
	for i := 0; i < 12; i++ {
		reads.Add(1)
		go func() {
			defer reads.Done()
			if _, err := s.teamService.ContestAccess(owner, contest.ID, time.Now()); err != nil {
				t.Error(err)
			}
			if _, err := s.teamService.Scoreboard(owner, contest.ID, time.Now()); err != nil {
				t.Error(err)
			}
		}()
	}
	doneReads := make(chan struct{})
	go func() { reads.Wait(); close(doneReads) }()
	select {
	case <-doneReads:
	case <-time.After(8 * time.Second):
		t.Fatal("parallel contest reads exhausted the pool")
	}

	for _, path := range []string{"/healthz", "/auth/recaptcha-policy", "/auth/me"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
}
