package integration

import (
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/domain"
	"hsoj/internal/problem"
	"hsoj/internal/store"
)

func TestSQLProblemDirectoryVisibilityAndPublishedMetadata(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("directory-a", "directory-r", time.Minute, time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	account := func() auth.User {
		t.Helper()
		u, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "directory")
		if err != nil {
			t.Fatal(err)
		}
		if err := accounts.SetRole(u.ID, "user"); err != nil {
			t.Fatal(err)
		}
		return u
	}
	owner, reader, outsider := account(), account(), account()
	domains := domain.NewService(accounts)
	if err := domains.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	team, err := domains.CreateTeam(owner.ID, domain.TeamInput{Name: "Directory team", Slug: "dir-" + uuid.NewString(), JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := domains.JoinByUUID(reader.ID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	s := problem.NewService(sqlProblemIdentities{accounts, domains})
	s.SetDomainPermissions(domains)
	if err := s.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	prefix := "directory-" + uuid.NewString()
	tagPrefix := "dir-" + uuid.NewString()[:8]
	create := func(suffix string, visibility problem.Visibility, home uuid.UUID, publish bool) problem.ProblemDetail {
		t.Helper()
		input, output := "1", "2"
		p, err := s.CreateProblem(owner.ID, problem.ProblemInput{
			Slug: prefix + suffix, DomainID: home, Visibility: visibility, TypeCode: "traditional",
			Branches: []problem.LocalizedContent{{Branch: "Default", Language: "en-US", Title: "Published title", Statement: "Full statement stays in details", Samples: []problem.StatementSample{{Input: &input, Output: &output}}}},
			Tags:     []string{tagPrefix + "-old"}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
		})
		if err != nil {
			t.Fatal(err)
		}
		if publish {
			p, err = s.PublishRevision(owner.ID, p.Slug, p.CurrentRevisionID, "publish directory fixture")
			if err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	public := create("-public", problem.VisibilityPublic, uuid.Nil, true)
	private := create("-private", problem.VisibilityPrivate, uuid.Nil, true)
	unlisted := create("-unlisted", problem.VisibilityUnlisted, uuid.Nil, true)
	create("-draft", problem.VisibilityPublic, uuid.Nil, false)
	teamProblem := create("-team", problem.VisibilityPublic, team.ID, true)
	grant := func(p problem.ProblemDetail, permission problem.Permission, effect problem.Effect) {
		t.Helper()
		if _, err := s.CreateGrant(owner.ID, p.Slug, problem.GrantInput{Subject: problem.SubjectUser, SubjectID: reader.ID, Permission: permission, Effect: effect, Reason: "directory permission"}); err != nil {
			t.Fatal(err)
		}
	}
	grant(private, problem.PermissionEdit, problem.EffectAllow)
	grant(unlisted, problem.PermissionView, problem.EffectAllow)
	grant(private, problem.PermissionView, problem.EffectDeny)
	if _, err := s.PutBranch(owner.ID, public.Slug, "Default", problem.LocalizedContent{Branch: "Default", Title: "Unpublished title", Statement: "Draft body"}, "new draft"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProblemMetaUpdateRequest(owner.ID, public.Slug, problem.ProblemMetaUpdate{Tags: &[]string{tagPrefix + "-new"}}); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		actor  uuid.UUID
		filter problem.ListFilter
		want   []string
	}{
		{reader.ID, problem.ListFilter{Q: prefix}, []string{public.Slug, teamProblem.Slug, unlisted.Slug}},
		{outsider.ID, problem.ListFilter{Q: prefix}, []string{public.Slug}},
		{reader.ID, problem.ListFilter{Q: prefix, DomainID: &uuid.Nil}, []string{public.Slug, unlisted.Slug}},
		{reader.ID, problem.ListFilter{Q: prefix, DomainID: &team.ID}, []string{teamProblem.Slug}},
		{reader.ID, problem.ListFilter{Q: prefix, Tags: []string{tagPrefix + "-new"}}, nil},
		{owner.ID, problem.ListFilter{Q: prefix, Tags: []string{tagPrefix + "-new"}}, []string{public.Slug}},
	} {
		items := s.ListProblems(tc.actor, tc.filter)
		page, total, err := s.ListProblemPage(tc.actor, tc.filter, 1, 1)
		if err != nil || total != len(tc.want) || len(page) != min(1, len(tc.want)) {
			t.Fatalf("paged SQL visibility: total=%d want=%v err=%v", total, tc.want, err)
		}
		if len(page) > 0 && page[0].Slug != tc.want[0] {
			t.Fatal("paged result order changed")
		}

		if len(items) != len(tc.want) {
			t.Fatalf("directory visibility: filter=%+v got=%d want=%v", tc.filter, len(items), tc.want)
		}
		for i, item := range items {
			if item.Slug != tc.want[i] || item.CurrentRevision.Branches[0].Statement != "" || len(item.CurrentRevision.Branches[0].Samples) != 0 {
				t.Fatalf("directory leaked body/history or changed order: %+v", item)
			}
			if item.ID == public.ID && tc.actor != owner.ID && item.CurrentRevision.Branches[0].Title != "Published title" {
				t.Fatal("reader saw an unpublished title")
			}
		}
	}
	if history, err := s.ReaderRevisions(outsider.ID, unlisted.Slug); err != nil || len(history) == 0 {
		t.Fatal("link-only published history became inaccessible", err)
	}
	if tags := s.ListTags(tagPrefix+"-new", 10); len(tags) != 1 || tags[0].UsageCount != 1 {
		t.Fatalf("direct tag counts: %+v", tags)
	}
	if banks := s.Banks(); len(banks) == 0 || !banks[0].IsPrimary {
		t.Fatalf("direct bank ordering: %+v", banks)
	}
	var after int
	if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history`).Scan(&after); err != nil || before != after {
		t.Fatalf("directory reads changed history: before=%d after=%d err=%v", before, after, err)
	}
	detail, err := s.Problem(owner.ID, public.Slug)
	if err != nil || len(detail.Revisions) < 3 || detail.Revisions[len(detail.Revisions)-1].Branches[0].Statement == "" {
		t.Fatal("directory projection altered stored statement history")
	}
}
