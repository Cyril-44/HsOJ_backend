package problem

import (
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

func TestSQLBoundFileDownloadTracksCurrentProblemBinding(t *testing.T) {
	dsn := os.Getenv("UNIFIED_MODEL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated current-schema database")
	}
	database, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.DB.Close()
	accounts := auth.New("isolated-bound-file-access", "isolated-bound-file-refresh", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	// The first registration bootstraps an administrator; keep that identity
	// separate so neither problem owner inherits administrator rights.
	_ = registerBoundFileUser(t, accounts, "Bootstrap")
	owner, stranger := registerBoundFileUser(t, accounts, "Owner"), registerBoundFileUser(t, accounts, "Stranger")
	domains := teamModel.NewService(accounts)
	if err := domains.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	service := NewService(sqlWorkspaceIdentities{accounts, domains})
	if err := service.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	oldSlug, newSlug := "bound-old-"+uuid.NewString(), "bound-new-"+uuid.NewString()
	for _, p := range []struct {
		owner uuid.UUID
		slug  string
	}{{owner.ID, oldSlug}, {stranger.ID, newSlug}} {
		if _, err := service.CreateProblem(p.owner, ProblemInput{Slug: p.slug, TypeCode: "traditional", Branches: []LocalizedContent{{Branch: "Default", Title: p.slug}}, TimeLimitMS: 1000, MemoryLimitKB: 262144}); err != nil {
			t.Fatal(err)
		}
	}
	fileID := uuid.New()
	if _, err := database.DB.Exec(`INSERT INTO storage.files(id,object_key,category,owner_id,problem_slug) VALUES($1::uuid,$1::text,'testdata',$2,$3)`, fileID, owner.ID, oldSlug); err != nil {
		t.Fatal(err)
	}
	if !service.CanDownloadBoundFile(owner.ID, fileID, oldSlug) {
		t.Fatal("current owner could not download the exactly bound file")
	}
	if _, err := database.DB.Exec(`UPDATE storage.files SET problem_slug=$2 WHERE id=$1`, fileID, newSlug); err != nil {
		t.Fatal(err)
	}
	if service.CanDownloadBoundFile(owner.ID, fileID, oldSlug) {
		t.Fatal("stale slug authorized a file after its binding moved")
	}
	if service.CanDownloadBoundFile(owner.ID, fileID, newSlug) {
		t.Fatal("old owner inherited access to the new problem binding")
	}
}

func registerBoundFileUser(t *testing.T, accounts *auth.Service, name string) auth.User {
	t.Helper()
	user, _, err := accounts.Register(uuid.NewString()+"@bound-file.example", "password1234", name)
	if err != nil {
		t.Fatal(err)
	}
	return user
}
