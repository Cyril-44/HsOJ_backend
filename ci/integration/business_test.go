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

		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		db.RestoreProblem = s.RestoreAudit
		return s
	}
	p1, p2 := openProblem(), openProblem()
	slug := "sql-" + uuid.NewString()
	created, err := p1.CreateProblem(owner.ID, problem.ProblemInput{Slug: slug, Branches: []problem.LocalizedContent{{Branch: "zh-CN", Title: "original"}}, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144})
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
	if _, err := putStatementBranch(p2, owner.ID, slug, "zh-CN", problem.LocalizedContent{Branch: "zh-CN", Title: ""}, "invalid title"); err != problem.ErrInvalidInput {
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
	published, err := publishStatement(p1, owner.ID, slug, updated.CurrentRevisionID, "publish original configuration")
	if err != nil {
		t.Fatal(err)
	}
	metadataDraft, err := p2.ProblemMetaUpdateRequest(owner.ID, slug, problem.ProblemMetaUpdate{Languages: &[]problem.ProblemLanguage{}, Tags: &[]string{"unpublished-tag"}})
	if err != nil || metadataDraft.CurrentRevision.State != problem.StateDraft || len(metadataDraft.Languages) != 0 {
		t.Fatalf("metadata was not saved as a draft: %+v %v", metadataDraft, err)
	}
	reloadedDraft, err := p1.Problem(owner.ID, slug)
	if err != nil || reloadedDraft.CurrentRevisionID != metadataDraft.CurrentRevisionID || len(reloadedDraft.Languages) != 0 {
		t.Fatalf("draft metadata lost across instances: %+v %v", reloadedDraft, err)
	}
	active, ok := problem.PublishedDetail(reloadedDraft)
	if !ok || active.CurrentRevisionID != published.CurrentRevisionID || len(active.Languages) != 3 || len(active.Tags) != 0 {
		t.Fatal("published snapshot changed when a draft was saved")
	}
	readerView, err := p2.SystemReaderProblem(member.ID, slug)
	if err != nil || readerView.CurrentRevisionID != published.CurrentRevisionID || len(readerView.Languages) != 3 {
		t.Fatalf("reader received an unpublished SQL configuration: %+v %v", readerView, err)
	}
	if _, err := publishStatement(p1, owner.ID, slug, metadataDraft.CurrentRevisionID, "publish updated configuration"); err != nil {
		t.Fatal(err)
	}
	readerView, err = p2.SystemReaderProblem(member.ID, slug)
	if err != nil || len(readerView.Languages) != 0 || len(readerView.Tags) != 1 {
		t.Fatalf("published metadata snapshot was not persisted: %+v %v", readerView, err)
	}
	if _, err := restoreStatement(p1, owner.ID, slug, created.CurrentRevision.ID, "restore"); err != nil {
		t.Fatal(err)
	}
	if err := p2.DeleteProblem(owner.ID, slug, "hide"); err != nil {
		t.Fatal(err)
	}
	// Registration promotes the first account to bootstrap admin. Downgrade it
	// here so the restore denial below exercises the ordinary owner role.
	if err := accounts.SetRole(owner.ID, "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := p1.RestoreProblem(owner.ID, slug, "unhide"); !errors.Is(err, problem.ErrUnauthorized) {
		t.Fatalf("problem owner restored deleted problem: %v", err)
	}
	admin, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.SetRole(admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := p1.RestoreProblem(admin.ID, slug, "unhide"); err != nil {
		t.Fatal(err)
	}
	detail, err := p2.Problem(owner.ID, slug)
	if err != nil || detail.DeletedAt != nil || detail.CurrentRevision.RevisionNo < 3 {
		t.Fatalf("problem history lost: %+v %v", detail, err)
	}
	// A mixed personal/team assignment is one transaction with restorable history.
	batch := problem.BatchGrantInput{Subjects: []problem.GrantSubject{{Kind: problem.SubjectUser, ID: member.ID}, {Kind: problem.SubjectDomain, ID: team.ID}}, Permissions: []problem.Permission{problem.PermissionView, problem.PermissionEdit}, Effect: "allow", Reason: "SQL batch grant"}
	grants, err := p1.BatchGrants(owner.ID, slug, batch)
	if err != nil || len(grants) != 4 {
		t.Fatalf("SQL batch grants: %+v %v", grants, err)
	}
	reader, err := p2.ReaderProblem(member.ID, slug)
	if err != nil || reader.Permissions == nil || !reader.Permissions.Edit || reader.Permissions.AssignPermissions {
		t.Fatalf("SQL capabilities: %+v %v", reader.Permissions, err)
	}
	if _, err := p2.BatchGrants(member.ID, slug, batch); err == nil {
		t.Fatal("SQL editor assigned grants")
	}
	if err := db.DB.QueryRow(`SELECT change_id FROM audit.row_history WHERE table_name='problem.problems' AND entity_id=$1 AND action='BatchGrants' ORDER BY id DESC LIMIT 1`, created.ID.String()).Scan(&changeID); err != nil {
		t.Fatal(err)
	}
	var historyCount int
	if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE change_id=$1 AND table_name='problem.problems'`, changeID).Scan(&historyCount); err != nil || historyCount != 1 {
		t.Fatalf("incomplete batch history: %d %v", historyCount, err)
	}
	invalid := batch
	invalid.Subjects = append(append([]problem.GrantSubject{}, batch.Subjects...), problem.GrantSubject{Kind: problem.SubjectUser, ID: uuid.Nil})
	if _, err := p2.BatchGrants(owner.ID, slug, invalid); err == nil {
		t.Fatal("invalid SQL batch accepted")
	}
	if current, err := p2.Grants(owner.ID, slug); err != nil || len(current) != 4 || current[0].ID != grants[0].ID && current[0].ID != grants[1].ID && current[0].ID != grants[2].ID && current[0].ID != grants[3].ID {
		t.Fatal("invalid SQL batch changed grants")
	}
	if err := db.RollbackChange(context.Background(), changeID, owner.ID, "restore batch assignment"); err != nil {
		t.Fatal(err)
	}
	if _, err := p2.ReaderProblem(member.ID, slug); err == nil {
		t.Fatal("batch rollback left delegated access")
	}
	if current, err := p2.Grants(owner.ID, slug); err != nil || len(current) != 0 {
		t.Fatalf("batch rollback left grants: %+v %v", current, err)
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
	contest, err := first.CreateContest(owner.ID, domain.ContestInput{DomainID: team.ID, Name: "SQL contest", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: domain.FormatCSP, Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: slug}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Register(member.ID, contest.ID); err != nil {
		t.Fatal(err)
	}
	if err := first.Withdraw(member.ID, contest.ID, "withdraw"); err != nil {
		t.Fatal(err)
	}
	name, description, mode := "Edited SQL contest", "Updated introduction", "submission_lock"
	penalty := 7
	if _, err := second.UpdateContest(owner.ID, contest.ID, domain.ContestUpdate{Name: &name, Description: &description, PenaltyMode: &mode, PenaltyMinutes: &penalty, Reason: "edit SQL contest"}); err != nil {
		t.Fatal(err)
	}
	third := openDomain()
	edited, ok := third.Contest(contest.ID)
	if !ok || edited.Name != name || edited.Description != description || edited.PenaltyMode != mode || edited.PenaltyMinutes != penalty {
		t.Fatalf("contest edit did not survive reopen: %+v", edited)
	}
	access, err := third.ContestAccess(owner.ID, contest.ID, time.Now().UTC())
	if err != nil || !access.Manage || !access.Scoreboard {
		t.Fatalf("persisted manager scoreboard: %+v %v", access, err)
	}
	if _, err := third.Scoreboard(owner.ID, contest.DomainID, contest.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	invalidPenalty := -1
	if _, err := first.UpdateContest(owner.ID, contest.ID, domain.ContestUpdate{PenaltyMinutes: &invalidPenalty, Reason: "invalid SQL contest edit"}); err != domain.ErrInvalidInput {
		t.Fatalf("invalid contest edit accepted: %v", err)
	}
	var contestChange uuid.UUID
	if err := db.DB.QueryRow(`SELECT change_id FROM audit.row_history WHERE entity_id=$1 AND action='UpdateContest' ORDER BY id DESC LIMIT 1`, contest.ID.String()).Scan(&contestChange); err != nil {
		t.Fatal(err)
	}
	if err := db.RollbackChange(context.Background(), contestChange, owner.ID, "restore SQL contest rules"); err != nil {
		t.Fatal(err)
	}
	restored, _ := second.Contest(contest.ID)
	if restored.Name != contest.Name || restored.Description != "" || restored.PenaltyMinutes != 0 {
		t.Fatalf("contest rule restore failed: %+v", restored)
	}
	var contestHistory int
	if err := db.DB.QueryRow(`SELECT count(*) FROM audit.row_history WHERE entity_id=$1 AND action='UpdateContest'`, contest.ID.String()).Scan(&contestHistory); err != nil || contestHistory != 1 {
		t.Fatalf("original contest edit history changed: %d %v", contestHistory, err)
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
