package integration

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

func TestSQLSubmissionSharingCrossInstanceConflictAndRestore(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("a", "r", time.Minute, time.Hour)
	if err = accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	owner, _, err := accounts.Register(uuid.NewString()+"@example.test", "password1234", "sharing owner")
	if err != nil {
		t.Fatal(err)
	}
	viewer, _, err := accounts.Register(uuid.NewString()+"@example.test", "password1234", "sharing viewer")
	if err != nil {
		t.Fatal(err)
	}
	domains := teamModel.NewService(accounts)
	if err = domains.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	problems := problem.NewService(sqlProblemIdentities{accounts, domains})
	if err = problems.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	slug := "sharing-" + uuid.NewString()
	p, err := problems.CreateProblem(owner.ID, problem.ProblemInput{Slug: slug, TypeCode: "traditional", Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Sharing fixture"}}, Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = publishStatement(problems, owner.ID, slug, p.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	if _, err = publishDataset(problems, owner.ID, slug, datasetInput{TypeCode: "traditional", Groups: []problem.DraftGroup{{Name: "Default", Score: 100, ScoringType: "sum", Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}}}}, Reason: "publish data"}); err != nil {
		t.Fatal(err)
	}
	open := func() *judge.Service {
		s := judge.NewService(problems, sqlJudgeIdentities{accounts, domains})
		s.SetObjectStore(testObjects{})
		s.SetStorageInfo("127.0.0.1:9000", "fixture", false)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	ctx := context.Background()
	first, second := open(), open()
	created, err := first.Create(ctx, judge.SubmissionInput{Actor: owner.ID, ProblemSlug: slug, Language: "cpp/17", SourceText: "int main(){}"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = second.View(viewer.ID, created.ID); !errors.Is(err, judge.ErrSubmissionForbidden) {
		t.Fatal("private record visible", err)
	}
	shared, err := first.UpdateSharing(ctx, owner.ID, created.ID, judge.SharingInput{ExpectedVersion: 1, IsPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	view, err := second.View(viewer.ID, created.ID)
	if err != nil || view.SourceAvailable || view.Source != nil || view.Sharing.ID != shared.ID {
		t.Fatal("cross-instance closed-source sharing", err)
	}
	items, total, err := second.ListPaged(viewer.ID, judge.SubmissionQuery{Scope: "public", ProblemSlug: slug, Page: 1, PageSize: 1})
	if err != nil || total != 1 || len(items) != 1 || items[0].Source != nil {
		t.Fatal("public SQL page", err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, s := range []*judge.Service{first, second} {
		go func(s *judge.Service) {
			<-start
			_, err := s.UpdateSharing(ctx, owner.ID, created.ID, judge.SharingInput{ExpectedVersion: shared.Version, IsPublic: true, IsOpenSource: true})
			results <- err
		}(s)
	}
	close(start)
	won, conflicts := 0, 0
	for range 2 {
		err := <-results
		if err == nil {
			won++
		} else if errors.Is(err, judge.ErrSharingConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if won != 1 || conflicts != 1 {
		t.Fatal("concurrent writes lost conflict", won, conflicts)
	}
	view, err = open().View(viewer.ID, created.ID)
	if err != nil || !view.SourceAvailable || view.Source == nil || *view.Source != "int main(){}" {
		t.Fatal("source sharing unavailable after restart", err)
	}
	private, err := first.UpdateSharing(ctx, owner.ID, created.ID, judge.SharingInput{ExpectedVersion: shared.Version + 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = second.View(viewer.ID, created.ID); !errors.Is(err, judge.ErrSubmissionForbidden) {
		t.Fatal("revoked sharing remained visible")
	}
	restored, err := second.UpdateSharing(ctx, owner.ID, created.ID, judge.SharingInput{ExpectedVersion: private.Version, RestoreID: shared.ID})
	if err != nil || restored.ID == shared.ID || restored.RestoredFrom != shared.ID || restored.IsOpenSource || !restored.IsPublic {
		t.Fatal("history restore failed", err)
	}
	history, err := open().SharingHistory(ctx, owner.ID, created.ID)
	if err != nil || len(history) != 5 || history[3].ID != shared.ID || history[4].ID != created.Sharing.ID {
		t.Fatal("immutable history changed", err)
	}
	if _, err = first.Rejudge(ctx, owner.ID, created.ID, "verify independent sharing", nil); err != nil {
		t.Fatal(err)
	}
	view, err = second.View(owner.ID, created.ID)
	if err != nil || view.Sharing.ID != restored.ID || view.CurrentRevision.RevisionNo != 2 {
		t.Fatal("rejudge rewrote sharing", err)
	}
	var changes int
	if err = db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name='judge.submissions' AND entity_id=$1 AND action='submission.sharing'`, created.ID.String()).Scan(&changes); err != nil || changes != 4 {
		t.Fatal("sharing audit evidence missing", changes, err)
	}
}
