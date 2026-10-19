package integration

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/content"
	"hsoj/internal/domain"
	"hsoj/internal/problem"
	"hsoj/internal/store"
)

type sqlProblemIdentities struct {
	accounts *auth.Service
	domains  *domain.Service
}

func (i sqlProblemIdentities) IsAdmin(id uuid.UUID) bool { return i.accounts.IsAdmin(id) }
func (i sqlProblemIdentities) TeamIDsForUser(id uuid.UUID) []uuid.UUID {
	out := []uuid.UUID{}
	for _, team := range i.domains.TeamsForUser(id) {
		out = append(out, team.ID)
	}
	return out
}

func TestSQLBusinessHistoryAndVisibilityAcrossInstances(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("a", "r", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	owner, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "owner")
	if err != nil {
		t.Fatal(err)
	}
	member, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "member")
	if err != nil {
		t.Fatal(err)
	}
	openDomain := func() *domain.Service {
		s := domain.NewService(accounts)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	first, second := openDomain(), openDomain()
	team, err := first.CreateTeam(owner.ID, domain.TeamInput{Name: "SQL team", Slug: "sql-" + uuid.NewString(), JoinType: domain.JoinOpen, IsPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.JoinByUUID(member.ID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if !first.IsMember(team.ID, member.ID) {
		t.Fatal("membership hidden in process memory")
	}
	if err := first.RemoveMember(owner.ID, team.ID, member.ID, "remove", false); err != nil {
		t.Fatal(err)
	}
	if second.IsMember(team.ID, member.ID) {
		t.Fatal("removed membership remains cached")
	}
	var changeID uuid.UUID
	if err := db.DB.QueryRow(`SELECT change_id FROM audit.row_history WHERE table_name='domain.members' AND parent_id=$1 AND entity_id=$2 AND action='RemoveMember' ORDER BY id DESC LIMIT 1`, team.ID.String(), member.ID.String()).Scan(&changeID); err != nil {
		t.Fatal(err)
	}
	if err := db.RollbackChange(context.Background(), changeID, owner.ID, "restore membership"); err != nil {
		t.Fatal(err)
	}
	if !second.IsMember(team.ID, member.ID) {
		t.Fatal("rollback did not restore membership")
	}
	if err := db.RollbackChange(context.Background(), changeID, owner.ID, "repeat rollback"); !errors.Is(err, store.ErrHistoryConflict) {
		t.Fatal("rollback overwrote a later operation")
	}

	openProblem := func() *problem.Service {
		s := problem.NewService(sqlProblemIdentities{accounts, second})
		s.SetDomainPermissions(second)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	p1, p2 := openProblem(), openProblem()
	slug := "sql-" + uuid.NewString()
	created, err := p1.CreateProblem(owner.ID, problem.ProblemInput{Slug: slug, Branches: []problem.LocalizedContent{{Branch: "zh-CN", Title: "original"}}, TypeCode: "traditional", Visibility: problem.VisibilityPrivate, TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	problemHistoryCount := func() int {
		t.Helper()
		var count int
		if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name IN ('problem.problems','problem.revisions') AND (entity_id=$1 OR parent_id=$1)`, created.ID.String()).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	historyBefore := problemHistoryCount()
	invalidBranches := []problem.LocalizedContent{{Branch: "zh-CN", Title: "original"}, {Branch: "English", Title: " \n\t"}}
	if _, err := p2.UpdateProblem(owner.ID, slug, problem.ProblemUpdate{Branches: &invalidBranches, Reason: "invalid title"}); err != problem.ErrInvalidInput {
		t.Fatalf("SQL full update accepted a blank title: %v", err)
	}
	if _, err := p2.PutBranch(owner.ID, slug, "zh-CN", problem.LocalizedContent{Branch: "zh-CN", Title: ""}, "invalid title"); err != problem.ErrInvalidInput {
		t.Fatalf("SQL branch update accepted a blank title: %v", err)
	}
	unchanged, err := p1.Problem(owner.ID, slug)
	if err != nil || len(unchanged.Revisions) != 1 || unchanged.CurrentRevision.Branches[0].Title != "original" || problemHistoryCount() != historyBefore {
		t.Fatalf("rejected title changed SQL rows or history: %+v %v", unchanged, err)
	}
	updated, err := p2.UpdateProblem(owner.ID, slug, problem.ProblemUpdate{Branches: &[]problem.LocalizedContent{{Branch: "zh-CN", Title: "edited"}}, Reason: "SQL edit"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.CurrentRevision.RevisionNo != 2 {
		t.Fatal("revision not appended")
	}
	if _, err := p1.RestoreRevision(owner.ID, slug, created.CurrentRevision.ID, "restore"); err != nil {
		t.Fatal(err)
	}
	if err := p2.DeleteProblem(owner.ID, slug, "hide"); err != nil {
		t.Fatal(err)
	}
	if _, err := p1.RestoreProblem(owner.ID, slug, "unhide"); err != nil {
		t.Fatal(err)
	}
	detail, err := p2.Problem(owner.ID, slug)
	if err != nil || detail.DeletedAt != nil || len(detail.Revisions) < 3 {
		t.Fatalf("problem history lost: %+v %v", detail, err)
	}
	openContent := func() *content.Service {
		s := content.NewService(second, accounts)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	c1, c2 := openContent(), openContent()
	blogSlug := "sql-" + uuid.NewString()
	_, _, err = c1.CreatePost(owner.ID, content.PostInput{DomainID: team.ID, Slug: blogSlug, Title: "SQL blog", Body: "original", Visibility: content.VisibilityDomain})
	if err != nil {
		t.Fatal(err)
	}

	// A history write failure must roll back both the content and its revision.
	_, err = db.DB.Exec(`CREATE FUNCTION audit.test_reject_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.reason='force history failure' THEN RAISE EXCEPTION 'test history failure'; END IF;RETURN NEW;END $$; CREATE TRIGGER test_reject_history BEFORE INSERT ON audit.row_history FOR EACH ROW EXECUTE FUNCTION audit.test_reject_insert()`)
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Exec(`DROP TRIGGER test_reject_history ON audit.row_history;DROP FUNCTION audit.test_reject_insert()`)
	changedBody := "must not commit"
	if _, _, err := c1.UpdatePost(owner.ID, blogSlug, content.PostUpdate{Body: &changedBody, Reason: "force history failure"}); err == nil {
		t.Fatal("content succeeded without history")
	}
	beforeFailure, revisionsAfterFailure, err := c2.Post(owner.ID, blogSlug)
	if err != nil || beforeFailure.Body != "original" || len(revisionsAfterFailure) != 1 {
		t.Fatal("history failure partially committed content")
	}
	reply, err := c2.CreateComment(member.ID, blogSlug, uuid.Nil, "comment")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c1.UpdateComment(member.ID, reply.ID, "edited", "edit reply"); err != nil {
		t.Fatal(err)
	}
	revisions, err := c2.CommentRevisions(member.ID, reply.ID)
	if err != nil || len(revisions) != 2 {
		t.Fatalf("comment revisions=%d err=%v", len(revisions), err)
	}
	if err := c1.DeleteComment(member.ID, reply.ID, "hide reply"); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.RestoreComment(member.ID, reply.ID, "restore reply"); err != nil {
		t.Fatal(err)
	}
	operations, err := c1.CommentOperations(member.ID, reply.ID)
	if err != nil || len(operations) < 4 {
		t.Fatalf("reply history lost: %d %v", len(operations), err)
	}
	discussion, _, err := c1.CreateDiscussion(owner.ID, content.DiscussionInput{DomainID: team.ID, Title: "SQL discussion", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.SetDiscussionLock(owner.ID, discussion.ID, true, "lock"); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.SetDiscussionPin(owner.ID, discussion.ID, true, "pin"); err != nil {
		t.Fatal(err)
	}
	current, _, err := c1.Discussion(member.ID, discussion.ID)
	if err != nil || !current.IsLocked || !current.IsPinned {
		t.Fatalf("discussion changes lost: %+v %v", current, err)
	}
	now := time.Now().UTC()
	contest, err := first.CreateContest(owner.ID, domain.ContestInput{DomainID: team.ID, Name: "SQL contest", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: domain.FormatFullyOpen, Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: slug}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Register(member.ID, contest.ID, "register"); err != nil {
		t.Fatal(err)
	}
	if err := first.Withdraw(member.ID, contest.ID, "withdraw"); err != nil {
		t.Fatal(err)
	}
	var history int
	if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE entity_id=$1`, member.ID.String()).Scan(&history); err != nil || history < 3 {
		t.Fatalf("relation history=%d err=%v", history, err)
	}
	var sources int
	if err := db.DB.QueryRow(`SELECT count(DISTINCT source) FROM audit.events WHERE actor_id IN ($1,$2)`, owner.ID, member.ID).Scan(&sources); err != nil || sources < 5 {
		t.Fatalf("audit categories=%d err=%v", sources, err)
	}
}
