package problem

import (
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/domain"
)

// fakeDirectory satisfies both problem.IdentityDirectory and
// domain.IdentitySource so the problem service can be wired against a real
// domain evaluator.
type fakeDirectory struct {
	users  map[uuid.UUID]string
	admins map[uuid.UUID]bool
	teams  map[uuid.UUID][]uuid.UUID
}

func newFakeDirectory() *fakeDirectory {
	return &fakeDirectory{users: map[uuid.UUID]string{}, admins: map[uuid.UUID]bool{}, teams: map[uuid.UUID][]uuid.UUID{}}
}

func (f *fakeDirectory) add(name string) uuid.UUID {
	id := uuid.New()
	f.users[id] = name
	return id
}

func (f *fakeDirectory) IsAdmin(id uuid.UUID) bool { return f.admins[id] }
func (f *fakeDirectory) IsActiveUser(id uuid.UUID) bool {
	_, ok := f.users[id]
	return ok
}
func (f *fakeDirectory) DisplayName(id uuid.UUID) string { return f.users[id] }
func (f *fakeDirectory) TeamIDsForUser(id uuid.UUID) []uuid.UUID {
	return f.teams[id]
}

func newDomainFixture(t *testing.T) (*Service, *domain.Service, *fakeDirectory, domain.Domain, uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	directory := newFakeDirectory()
	owner, member, outsider := directory.add("owner"), directory.add("member"), directory.add("outsider")
	domains := domain.NewService(directory)
	team, err := domains.CreateTeam(owner, domain.TeamInput{Name: "Team", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := domains.JoinByUUID(member, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	service := NewService(directory)
	service.SetDomainPermissions(domains)
	return service, domains, directory, team, owner, member, outsider
}

func TestProblemDomainTiers(t *testing.T) {
	service, _, _, team, owner, member, outsider := newDomainFixture(t)

	// Team tier: members create inside the domain; the problem defaults to
	// team-visible (public within the domain).
	created, err := service.CreateProblem(member, ProblemInput{
		DomainID: team.ID, Slug: "team-task", Branches: []LocalizedContent{{Branch: "en-US", Title: "Team task"}},
		TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.DomainID != team.ID || created.CurrentRevision.Visibility != VisibilityPublic || created.IsGloballyExposed {
		t.Fatalf("team problem defaults: %+v", created.Problem)
	}
	if _, err := service.PublishRevision(member, created.Slug, created.CurrentRevisionID, "publish team fixture"); err != nil {
		t.Fatal(err)
	}
	// Domain members read it; outsiders cannot.
	if _, err := service.Problem(owner, "team-task"); err != nil {
		t.Fatalf("domain member must read: %v", err)
	}
	if _, err := service.Problem(outsider, "team-task"); err != ErrNotFound {
		t.Fatalf("outsider must be locked out of team problems: %v", err)
	}
	// Outsiders cannot create team problems.
	if _, err := service.CreateProblem(outsider, ProblemInput{
		DomainID: team.ID, Slug: "intruder", Branches: []LocalizedContent{{Branch: "en-US", Title: "x"}},
		TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != ErrUnauthorized {
		t.Fatalf("outsider create must be denied: %v", err)
	}

	// Personal tier: a root-domain problem defaults to private (owner-only).
	personal, err := service.CreateProblem(outsider, ProblemInput{
		Slug: "my-draft", Branches: []LocalizedContent{{Branch: "en-US", Title: "Draft"}}, TypeCode: "traditional",
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if personal.DomainID != domain.GlobalDomainID || personal.CurrentRevision.Visibility != VisibilityPrivate {
		t.Fatalf("personal problem defaults: %+v", personal.Problem)
	}
	if _, err := service.Problem(member, "my-draft"); err != ErrNotFound {
		t.Fatalf("private personal problem must stay owner-only: %v", err)
	}
	if _, err := service.Problem(outsider, "my-draft"); err != nil {
		t.Fatalf("owner reads their private problem: %v", err)
	}
}

func TestProblemGlobalExposure(t *testing.T) {
	service, _, directory, team, owner, member, outsider := newDomainFixture(t)
	platform := directory.add("platform")
	directory.admins[platform] = true

	created, err := service.CreateProblem(member, ProblemInput{
		DomainID: team.ID, Slug: "exposable", Branches: []LocalizedContent{{Branch: "en-US", Title: "T"}},
		TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.PublishRevision(member, created.Slug, created.CurrentRevisionID, "publish exposure fixture"); err != nil {
		t.Fatal(err)
	}

	// Only platform administrators may promote a domain problem to
	// site-wide visibility; the flag then outranks the domain lock.
	if _, err := service.SetGlobalExposure(owner, "exposable", true, "highlight"); err != ErrUnauthorized {
		t.Fatalf("domain owner must not expose globally: %v", err)
	}
	if _, err := service.SetGlobalExposure(platform, "exposable", true, "  "); err != ErrInvalidInput {
		t.Fatalf("expose requires a reason: %v", err)
	}
	exposed, err := service.SetGlobalExposure(platform, "exposable", true, "featured contest warmup")
	if err != nil || !exposed.IsGloballyExposed {
		t.Fatalf("expose: %v %+v", err, exposed.Problem)
	}
	if _, err := service.Problem(outsider, "exposable"); err != nil {
		t.Fatalf("globally exposed problem must be readable site-wide: %v", err)
	}
	// Demotion restores the domain boundary.
	if _, err := service.SetGlobalExposure(platform, "exposable", false, "retract feature"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Problem(outsider, "exposable"); err != ErrNotFound {
		t.Fatalf("demoted problem must return behind the domain wall: %v", err)
	}
}
