package problem

import (
	"github.com/google/uuid"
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
