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
		Slug: "snap-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Snap"}}, TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.PublishRevision(ownerID, "snap-task", created.CurrentRevision.ID, "seed"); err != nil {
		t.Fatal(err)
	}
	publishTestdataFixture(t, s, ownerID, "snap-task", "traditional", []problem.DraftGroup{{
		Name: "g", ScoringType: "sum", Score: 100,
		Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2\n"}}},
	}})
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
		Actor: ownerID, ProblemSlug: "snap-task", Language: "python/3",
		SourceText: "print(2)", IdempotencyKey: "snap-once",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = view

	// Fresh server: checkpoint each service (entity rows for problem/judge,
	// whole-document for the low-volume services) and restore into it.
	stateStore := &store.MemStore{}
	for name, svc := range map[string]entityPersistable{"problem": s.problemService, "judge": s.judgeService} {
		records := svc.TakeDirtyEntities()
		if err := stateStore.SaveEntities(t.Context(), name, records); err != nil {
			t.Fatalf("save %s entities: %v", name, err)
		}
	}
	for name, service := range map[string]statefulService{
		"auth": s.auth, "domain": s.domainService, "content": s.contentService,
	} {
		doc, dirty := service.(interface{ TakeDirtyDoc() (any, bool) }).TakeDirtyDoc()
		if !dirty {
			t.Fatalf("%s must be dirty after seeding", name)
		}
		if err := stateStore.SaveState(t.Context(), name, doc); err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
	}
	restored := New(cfg)
	for name, svc := range map[string]entityPersistable{"problem": restored.problemService, "judge": restored.judgeService} {
		rows, err := stateStore.LoadEntities(t.Context(), name)
		if err != nil {
			t.Fatalf("load %s entities: %v", name, err)
		}
		for _, row := range rows {
			if err := svc.RestoreEntity(row.Type, row.ID, row.Raw); err != nil {
				t.Fatalf("restore %s %s/%s: %v", name, row.Type, row.ID, err)
			}
		}
		if err := svc.RestoreFinalize(); err != nil {
			t.Fatalf("finalize %s: %v", name, err)
		}
	}
	for name, service := range map[string]statefulService{
		"auth": restored.auth, "domain": restored.domainService, "content": restored.contentService,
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
