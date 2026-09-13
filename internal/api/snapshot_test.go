package api

import (
	"testing"
	"time"

	"github.com/google/uuid"

	contentPkg "hsoj/internal/content"
	"hsoj/internal/domain"
	"hsoj/internal/judge"
	platformConfig "hsoj/internal/platform/config"
	"hsoj/internal/problem"
	"hsoj/internal/store"
)

// Snapshot round-trip: every service's export must survive a JSON
// checkpoint + restore without losing state (the durability contract).
func TestServiceSnapshotsRoundTrip(t *testing.T) {
	cfg := platformConfig.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"}
	s := New(cfg)
	sinkBootstrapAdmin(t, s)

	// Seed a broad slice of state across all services.
	ownerID, ownerToken := fixUser(t, s, "snap-owner@hsoj.local")
	team, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "Snap Team", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.domainService.UpdateDomainProfile(ownerID, team.ID, domain.DomainProfileInput{
		Description: ptr("intro"), Reason: "seed",
	}); err != nil {
		t.Fatal(err)
	}
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "snap-task", Locale: "en-US", Title: "Snap", TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(ownerID, "snap-task", created.CurrentRevision.ID, "seed"); err != nil {
		t.Fatal(err)
	}
	testdata, err := s.problemService.CreateTestData(ownerID, "snap-task", problem.TestDataInput{
		ProblemRevisionID: &created.CurrentRevision.ID,
		Groups: []problem.GroupInput{{Name: "g", Cases: []problem.CaseInput{{
			Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2\n"},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishTestData(ownerID, "snap-task", testdata.ID.String(), "seed"); err != nil {
		t.Fatal(err)
	}
	post, _, err := s.contentService.CreatePost(ownerID, contentPkg.PostInput{
		Slug: "snap-blog", Title: "Snap blog", Body: "hello", Visibility: contentPkg.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.contentService.CreateComment(ownerID, "snap-blog", nilUUID(), "first!"); err != nil {
		t.Fatal(err)
	}
	view, err := s.judgeService.Create(t.Context(), judge.SubmissionInput{
		Actor: ownerID, ProblemSlug: "snap-task", Language: "python3",
		SourceText: "print(2)", IdempotencyKey: "snap-once",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = view

	// Fresh server: restore each service from the seeded server's export.
	stateStore := &store.MemStore{}
	for name, service := range map[string]statefulService{
		"auth": s.auth, "domain": s.domainService, "problem": s.problemService,
		"judge": s.judgeService, "content": s.contentService,
	} {
		if err := stateStore.SaveState(t.Context(), name, service.ExportState()); err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
	}
	restored := New(cfg)
	for name, service := range map[string]statefulService{
		"auth": restored.auth, "domain": restored.domainService, "problem": restored.problemService,
		"judge": restored.judgeService, "content": restored.contentService,
	} {
		if _, err := stateStore.LoadStateInto(t.Context(), name, service); err != nil {
			t.Fatalf("restore %s: %v", name, err)
		}
	}

	// Assertions: the restored world behaves identically.
	if _, ok := restored.auth.UserByID(ownerID); !ok {
		t.Fatal("auth state lost")
	}
	if profile, err := restored.domainService.DomainProfile(ownerID, team.ID); err != nil || profile.Description != "intro" {
		t.Fatalf("domain state lost: %+v %v", profile, err)
	}
	if _, err := restored.problemService.Problem(ownerID, "snap-task"); err != nil {
		t.Fatalf("problem state lost: %v", err)
	}
	if stored, _, err := restored.contentService.Post(ownerID, "snap-blog"); err != nil || stored.CommentCount != 1 {
		t.Fatalf("content state lost: %+v %v", stored, err)
	}
	if _, err := restored.judgeService.View(ownerID, view.ID); err != nil {
		t.Fatalf("judge state lost: %v", err)
	}
	_ = ownerToken
	_ = post
}

func nilUUID() uuid.UUID { return uuid.Nil }

func ptr(value string) *string { return &value }
