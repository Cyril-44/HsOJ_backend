package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

type identities struct{ accounts *auth.Service }

func (i identities) IsAdmin(id uuid.UUID) bool              { return i.accounts.IsAdmin(id) }
func (i identities) TeamIDsForUser(uuid.UUID) []uuid.UUID   { return nil }
func (i identities) IsTeamMember(uuid.UUID, uuid.UUID) bool { return false }

type objects struct{ db *sql.DB }

func (o objects) Put(ctx context.Context, owner uuid.UUID, slug, content, mime string) (judge.StoredObject, error) {
	id := uuid.NewString()
	sum := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(sum[:])
	_, err := o.db.ExecContext(ctx, `INSERT INTO storage.files(id,object_key,category,owner_id,problem_slug,content_type,size_bytes,checksum_sha256,created_by)VALUES($1::uuid,$1::text,'userdata',$2,$3,$4,$5,$6,$2)`, id, owner, slug, mime, len(content), hash)
	return judge.StoredObject{ID: id, ObjectKey: id, OwnerID: owner, Category: "userdata", ProblemSlug: slug, Bytes: int64(len(content)), SHA256: hash}, err
}
func (o objects) Record(id string) (judge.StoredObject, bool) {
	var r judge.StoredObject
	err := o.db.QueryRow(`SELECT id::text,object_key,category,owner_id,problem_slug,size_bytes,checksum_sha256 FROM storage.files WHERE id=$1`, id).Scan(&r.ID, &r.ObjectKey, &r.Category, &r.OwnerID, &r.ProblemSlug, &r.Bytes, &r.SHA256)
	return r, err == nil
}
func (o objects) Get(context.Context, string) (string, error) { return "", nil }

func TestSQLRenameAndForkKeepImmutableVersionsAndReferences(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	database, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.DB.Close()
	db := database.DB
	ctx := context.Background()
	accounts := auth.New("fixture-a", "fixture-r", time.Minute, time.Hour)
	if err = accounts.UseDatabase(db); err != nil {
		t.Fatal(err)
	}
	owner, _, err := accounts.Register(uuid.NewString()+"@rename.example", "password1234", "Rename owner")
	if err != nil {
		t.Fatal(err)
	}
	domains := teamModel.NewService(accounts)
	if err = domains.UseDatabase(db); err != nil {
		t.Fatal(err)
	}
	problems := problem.NewService(identities{accounts})
	if err = problems.UseDatabase(db); err != nil {
		t.Fatal(err)
	}
	files, err := storage.New("", "", "", "fixture", false, db)
	if err != nil {
		t.Fatal(err)
	}
	files.SetProblemFileRevisionHook(problems.RecordFileRevision)
	slug := "rename-" + uuid.NewString()
	created, err := problems.CreateProblem(owner.ID, problem.ProblemInput{Slug: slug, Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Stable"}}, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	file, err := files.PutNamed(ctx, storage.ProblemFile, owner.ID, slug, "one.in", "1", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	editor, _ := problems.Editor(owner.ID, slug)
	saved, err := problems.PatchEditor(owner.ID, slug, problem.EditorPatch{ExpectedRevisions: editor.SectionVersions, ProblemUpdate: problem.ProblemUpdate{Reason: "data"}, Testdata: &problem.EditorTestdata{Groups: []problem.DraftGroup{{Name: "one", Score: 100, ScoringType: "sum", Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{FileID: uuid.MustParse(file.ID)}, ExpectedOutput: problem.Asset{Text: "2"}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	published, err := problems.PublishEditor(owner.ID, slug, saved.Version, "publish")
	if err != nil {
		t.Fatal(err)
	}
	// Content-only forks must not reuse another problem's content-version row.
	plain, err := problems.CreateProblem(owner.ID, problem.ProblemInput{Slug: "plain-" + uuid.NewString(), Branches: []problem.LocalizedContent{{Branch: "Default", Title: "No files"}}, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	copied, err := problems.Fork(owner.ID, plain.Slug, plain.Slug+"-copy", plain.CurrentRevision.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if copied.OwnerID != owner.ID || copied.CurrentRevision.RevisionNo != 1 || len(copied.Revisions) != 1 {
		t.Fatal("incorrect SQL fork")
	}
	withFiles, err := problems.Fork(owner.ID, slug, slug+"-copy", published.RevisionID, func(snapshot *problem.HistoryDetail, target, reason string) (problem.FinishFork, error) {
		cloned, err := files.ClonePinned(ctx, file.ID, owner.ID, storage.ProblemFile, target, "one.in")
		if err != nil {
			return nil, err
		}
		snapshot.Testdata.Groups[0].Cases[0].Input.FileID = uuid.MustParse(cloned.ID)
		return func(tx *sql.Tx, slug, reason string) (uuid.UUID, error) {
			return files.CommitProblemFork(ctx, tx, owner.ID, target, slug, reason, []storage.FileRecord{cloned})
		}, nil
	})
	if err != nil {
		t.Fatal("SQL fork with files", err)
	}
	copyData, err := problems.EditorTestdata(owner.ID, withFiles.Slug)
	if err != nil {
		t.Fatal(err)
	}
	copyFiles, err := files.ProblemFilesAt(ctx, withFiles.Slug, withFiles.CurrentRevision.FileManifestID)
	if err != nil || len(copyFiles) != 1 || copyFiles[0].ID != copyData.Groups[0].Cases[0].Input.FileID.String() || copyFiles[0].ID == file.ID {
		t.Fatal("SQL fork components disagree", err)
	}
	copyHistory, err := problems.History(owner.ID, withFiles.Slug, "", 1, 20)
	if err != nil || len(copyHistory.Items) != 1 || withFiles.PublishedRevisionID != uuid.Nil {
		t.Fatal("SQL fork inherited history/publication", err)
	}
	// Competing target slugs and failed commits must leave staged files private.
	failedSlug := "failed-" + uuid.NewString()
	var stagedID, staging string
	_, err = problems.Fork(owner.ID, slug, failedSlug, published.RevisionID, func(snapshot *problem.HistoryDetail, stage, reason string) (problem.FinishFork, error) {
		cloned, err := files.ClonePinned(ctx, file.ID, owner.ID, storage.ProblemFile, stage, "one.in")
		if err != nil {
			return nil, err
		}
		stagedID, staging = cloned.ID, stage
		return func(tx *sql.Tx, target, reason string) (uuid.UUID, error) {
			if _, err := files.CommitProblemFork(ctx, tx, owner.ID, stage, target, reason, []storage.FileRecord{cloned}); err != nil {
				return uuid.Nil, err
			}
			return uuid.Nil, problem.ErrInvalidInput
		}, nil
	})
	if err != problem.ErrInvalidInput {
		t.Fatal("failed commit accepted", err)
	}
	var leaked bool
	if err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM problem.problems WHERE slug=$1) OR EXISTS(SELECT 1 FROM storage.problem_file_revisions WHERE problem_slug=$1)`, failedSlug).Scan(&leaked); err != nil || leaked {
		t.Fatal("failed fork left visible state", err)
	}
	staged, err := files.Record(stagedID)
	if err != nil || staged.ProblemSlug != staging {
		t.Fatal("failed fork exposed staged file", err)
	}
	competingTarget := "competing-" + uuid.NewString()
	outcomes := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := problems.Fork(owner.ID, slug, competingTarget, published.RevisionID, func(snapshot *problem.HistoryDetail, stage, reason string) (problem.FinishFork, error) {
				cloned, err := files.ClonePinned(ctx, file.ID, owner.ID, storage.ProblemFile, stage, "one.in")
				if err != nil {
					return nil, err
				}
				snapshot.Testdata.Groups[0].Cases[0].Input.FileID = uuid.MustParse(cloned.ID)
				return func(tx *sql.Tx, target, reason string) (uuid.UUID, error) {
					return files.CommitProblemFork(ctx, tx, owner.ID, stage, target, reason, []storage.FileRecord{cloned})
				}, nil
			})
			outcomes <- err
		}()
	}
	succeeded, conflicts := 0, 0
	for range 2 {
		err := <-outcomes
		if err == nil {
			succeeded++
		} else if err == problem.ErrSlugExists {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if succeeded != 1 || conflicts != 1 {
		t.Fatal("slug conflict was not atomic", succeeded, conflicts)
	}
	var bound int
	if err = db.QueryRow(`SELECT count(*) FROM storage.files WHERE problem_slug=$1`, competingTarget).Scan(&bound); err != nil || bound != 1 {
		t.Fatal("losing fork attached files", bound, err)
	}
	judging := judge.NewService(problems, identities{accounts})
	judging.SetObjectStore(objects{db})
	judging.SetStorageInfo("127.0.0.1:9000", "fixture", false)
	if err = judging.UseDatabase(db); err != nil {
		t.Fatal(err)
	}
	submission, err := judging.Create(ctx, judge.SubmissionInput{Actor: owner.ID, ProblemSlug: slug, Language: "cpp/17", SourceText: "int main(){}"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = judging.TemporaryFork(owner.ID, submission.ID); err != judge.ErrInvalidSubmission {
		t.Fatal("ordinary submissions must not be copied as temporary data", err)
	}
	var oldSubmission, oldRevision string
	contest, err := domains.CreateContest(owner.ID, teamModel.ContestInput{TeamID: uuid.Nil, Name: "Rename links", Slug: "contest-" + uuid.NewString(), StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Format: teamModel.FormatFullyOpen, Grants: []teamModel.ContestGrant{{SubjectKind: "sitewide", Permission: "view", Effect: "allow"}}, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`SELECT data::text FROM judge.submissions WHERE id=$1`, submission.ID.String()).Scan(&oldSubmission); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`SELECT row_to_json(r)::text FROM problem.revisions r WHERE id=$1`, published.RevisionID).Scan(&oldRevision); err != nil {
		t.Fatal(err)
	}
	target := slug + "-new"
	if err = rename(ctx, db, slug, target, false); err != nil {
		t.Fatal(err)
	}
	if _, err = problems.Editor(owner.ID, slug); err != nil {
		t.Fatal("preflight wrote data", err)
	}
	if err = rename(ctx, db, slug, target, true); err != nil {
		t.Fatal(err)
	}
	renamed, err := problems.Editor(owner.ID, target)
	if err != nil || renamed.ID != created.ID {
		t.Fatal("identity changed", err)
	}
	var afterSubmission, afterRevision string
	db.QueryRow(`SELECT data::text FROM judge.submissions WHERE id=$1`, submission.ID.String()).Scan(&afterSubmission)
	db.QueryRow(`SELECT row_to_json(r)::text FROM problem.revisions r WHERE id=$1`, published.RevisionID).Scan(&afterRevision)
	if oldSubmission != afterSubmission || oldRevision != afterRevision {
		t.Fatal("rename rewrote recorded snapshots")
	}
	updatedContest, ok := domains.Contest(contest.ID)
	if !ok || updatedContest.Problems[0].ProblemSlug != target {
		t.Fatal("contest link was not renamed")
	}
	var audits int
	if err = db.QueryRow(`SELECT count(*) FROM audit.row_history WHERE table_name='contest.contests' AND entity_id=$1 AND action='rename_problem' AND before_data->'problems'->0->>'problemSlug'=$2 AND after_data->'problems'->0->>'problemSlug'=$3`, contest.ID.String(), slug, target).Scan(&audits); err != nil || audits != 1 {
		t.Fatal("contest rename lacks immutable history", err)
	}
	var oldConfig, newConfig string
	if err = db.QueryRow(`SELECT data->'problems'->0->>'problemSlug' FROM contest.config_revisions WHERE contest_id=$1 AND revision_no=1`, contest.ID.String()).Scan(&oldConfig); err != nil || oldConfig != slug {
		t.Fatal("rename rewrote the original contest configuration snapshot", oldConfig, err)
	}
	if err = db.QueryRow(`SELECT data->'problems'->0->>'problemSlug' FROM contest.config_revisions WHERE contest_id=$1 AND revision_no=2`, contest.ID.String()).Scan(&newConfig); err != nil || newConfig != target {
		t.Fatal("contest rename did not append a configuration snapshot", newConfig, err)
	}
	view, err := judging.View(owner.ID, submission.ID)
	if err != nil || view.ProblemSlug != target {
		t.Fatal("historical submission lost current identifier", err)
	}
	list, total, err := judging.ListPaged(owner.ID, judge.SubmissionQuery{ProblemSlug: target, Page: 1, PageSize: 20})
	if err != nil || total != 1 || list[0].ProblemSlug != target {
		t.Fatal("renamed submission disappeared from list", err, total)
	}
	if _, err = judging.Rejudge(ctx, owner.ID, submission.ID, "rejudge renamed problem", nil); err != nil {
		t.Fatal("rejudge lost original problem", err)
	}
	current, err := files.ProblemFilesAt(ctx, target, renamed.CurrentRevision.FileManifestID)
	if err != nil || len(current) != 1 || current[0].ProblemSlug != target {
		t.Fatal("file history inaccessible", err)
	}
	if _, err = files.PutNamed(ctx, storage.ProblemFile, owner.ID, target, "two.in", "2", "text/plain"); err != nil {
		t.Fatal("cannot edit renamed file space", err)
	}
	latest, _ := problems.Editor(owner.ID, target)
	if !strings.Contains(latest.Slug, "-new") {
		t.Fatal("current name reverted")
	}
	if err = rename(ctx, db, target, slug, true); err != nil {
		t.Fatal("rollback rename", err)
	}
	rolledBack, _ := domains.Contest(contest.ID)
	if rolledBack.Problems[0].ProblemSlug != slug {
		t.Fatal("contest rollback failed")
	}
	var revisionCount int
	if err = db.QueryRow(`SELECT count(*) FROM contest.config_revisions WHERE contest_id=$1`, contest.ID.String()).Scan(&revisionCount); err != nil || revisionCount != 3 {
		t.Fatal("second rename did not append a new config snapshot", revisionCount, err)
	}
	if _, err = judging.View(owner.ID, submission.ID); err != nil {
		t.Fatal("submission inaccessible after rollback", err)
	}
}
