package problem

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRenameProblemPreservesIdentityAndAppendsHistory(t *testing.T) {
	s, _, owner, _, from := workspaceFixture(t)
	detail, err := s.Problem(owner, from)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateProblem(owner, ProblemInput{Slug: "rename-target-taken", TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "Taken"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RenameProblem(owner, from, RenameProblemInput{Slug: "rename-target-taken", ExpectedProblemID: detail.ID, ConfirmLinkLoss: true, Reason: "update public slug"}); !errors.Is(err, ErrSlugExists) {
		t.Fatalf("target collision not rejected: %v", err)
	}
	if _, err = s.RenameProblem(uuid.New(), from, RenameProblemInput{Slug: "renamed", ExpectedProblemID: detail.ID, ConfirmLinkLoss: true, Reason: "update public slug"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unauthorized rename: %v", err)
	}
	if _, err = s.RenameProblem(owner, from, RenameProblemInput{Slug: "renamed", ExpectedProblemID: detail.ID, Reason: "update public slug"}); !errors.Is(err, ErrLinkLossNotConfirmed) {
		t.Fatalf("missing confirmation: %v", err)
	}
	result, err := s.RenameProblem(owner, from, RenameProblemInput{Slug: "renamed", ExpectedProblemID: detail.ID, ConfirmLinkLoss: true, Reason: "update public slug"})
	if err != nil {
		t.Fatal(err)
	}
	if result.ID != detail.ID || result.PreviousSlug != from || result.Slug != "renamed" {
		t.Fatalf("bad result: %#v", result)
	}
	if _, err = s.Problem(owner, from); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old slug still resolves: %v", err)
	}
	after, err := s.Problem(owner, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	if after.ID != detail.ID || after.CurrentRevision.Action != "rename" || after.PublishedRevisionID != after.CurrentRevision.ID {
		t.Fatalf("rename changed identity/publication unexpectedly: %#v", after)
	}
	if err = s.DeleteProblem(owner, "renamed", "archive problem"); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.DeleteProblemWithResult(owner, "renamed", "archive again")
	if !errors.Is(err, ErrNotFound) || deleted.ArchivedSlug != "" {
		t.Fatalf("second delete should fail: %#v %v", deleted, err)
	}
}

func TestRenameProblemAcceptsMaximumUserReasonAndRecordsSlugs(t *testing.T) {
	s, _, owner, _, from := workspaceFixture(t)
	detail, err := s.Problem(owner, from)
	if err != nil {
		t.Fatal(err)
	}
	userReason := strings.Repeat("r", 2048)
	if _, err = s.RenameProblem(owner, from, RenameProblemInput{Slug: "reason-limit-target", ExpectedProblemID: detail.ID, ConfirmLinkLoss: true, Reason: userReason}); err != nil {
		t.Fatal(err)
	}
	updated, err := s.Problem(owner, "reason-limit-target")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(updated.CurrentRevision.Reason, from+`" -> "reason-limit-target"`) || !strings.HasSuffix(updated.CurrentRevision.Reason, userReason) {
		t.Fatalf("lifecycle reason lost slug transition or user reason: %q", updated.CurrentRevision.Reason)
	}
}

func TestDeleteProblemReleasesSlugAndKeepsArchivedRestoreIdentity(t *testing.T) {
	s, identities, owner, _, from := workspaceFixture(t)
	detail, _ := s.Problem(owner, from)
	longSlug := strings.Repeat("a", 128)
	_, err := s.RenameProblem(owner, from, RenameProblemInput{Slug: longSlug, ExpectedProblemID: detail.ID, ConfirmLinkLoss: true, Reason: "expand slug for archive test"})
	if err != nil {
		t.Fatal(err)
	}
	archived, err := s.DeleteProblemWithResult(owner, longSlug, "archive problem")
	if err != nil {
		t.Fatal(err)
	}
	if archived.ArchivedSlug != longSlug+"-"+archived.ArchivedSlug[len(longSlug)+1:] || len(archived.ArchivedSlug) != len(longSlug)+37 {
		t.Fatalf("invalid archive slug %q", archived.ArchivedSlug)
	}
	if _, err = s.DeleteProblemWithResult(owner, longSlug, "repeat delete"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeat deletion should fail: %v", err)
	}
	if _, err = s.CreateProblem(owner, ProblemInput{Slug: longSlug, TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: "replacement"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144}); err != nil {
		t.Fatalf("released slug unavailable: %v", err)
	}
	restored, err := s.RestoreProblem(identities.admin, archived.ArchivedSlug, "restore archived problem")
	if err != nil {
		t.Fatal(err)
	}
	if restored.ID != detail.ID || restored.Slug != archived.ArchivedSlug {
		t.Fatalf("restore reclaimed wrong identity/slug: %#v", restored)
	}
}
