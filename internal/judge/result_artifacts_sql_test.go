package judge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

type sqlJudgeArtifactStore struct{ base ArtifactStore }

func (f sqlJudgeArtifactStore) PrepareJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, size int64, scope JudgeArtifactScope) (StoredObject, error) {
	return f.base.PrepareJudgeArtifact(ctx, id, owner, slug, size, scope)
}

func (f sqlJudgeArtifactStore) RegisterJudgeArtifacts(ctx context.Context, tx *sql.Tx, records []StoredObject) error {
	if tx == nil {
		return ErrInvalidArtifactReference
	}
	for _, record := range records {
		if _, err := tx.ExecContext(ctx, `INSERT INTO storage.files(id,category,owner_id,problem_slug,path,object_key,content_type,size_bytes,checksum_sha256,created_by) VALUES($1::uuid,'judge_artifact',$2,$3::text,'',($1::uuid)::text,'application/octet-stream',$4,$5,$2)`, record.ID, record.OwnerID, record.ProblemSlug, record.Bytes, record.SHA256); err != nil {
			return err
		}
	}
	return nil
}

// This test exercises the real result transaction with worker references. It
// is intentionally restricted to disposable hsoj_ci_* databases.
func TestSQLResultRegistersScopedArtifactsAtomically(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated LIVE_DATABASE_URL required")
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	if (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || !strings.HasPrefix(database, "hsoj_ci_") {
		t.Skipf("refusing non-disposable database %q", database)
	}
	opened, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.DB.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	service, _, _, owner, _, _, objects := newJudgeFixture(t)
	if _, err := opened.DB.ExecContext(ctx, `INSERT INTO auth.users(id,email,password_hash,display_name) VALUES($1,$2,'fixture','Artifact result') ON CONFLICT(id) DO NOTHING`, owner, "judge-result-"+uuid.NewString()+"@example.test"); err != nil {
		t.Fatal(err)
	}
	if err := service.UseDatabase(opened.DB); err != nil {
		t.Fatal(err)
	}
	service.SetArtifactStore(sqlJudgeArtifactStore{base: objects})

	view, err := service.Create(ctx, SubmissionInput{Actor: owner, ProblemSlug: "judge-task", Language: "python/3", SourceText: "print(2)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	result := JobResult{
		JobID: view.CurrentRevision.JobID.String(), RunID: view.CurrentRevision.RunID, Attempt: view.CurrentRevision.RevisionNo,
		Verdict: "accepted", Score: 100, CaseCount: len(view.CurrentRevision.ExpectedCaseIDs),
	}
	for index, caseID := range view.CurrentRevision.ExpectedCaseIDs {
		result.CaseResults = append(result.CaseResults, CaseResult{JobID: result.JobID, RunID: result.RunID, CaseID: caseID, CaseNo: index + 1, Verdict: "accepted", Score: 100})
	}
	result.CaseResults[0].OutputFile = objects.artifacts.attach(&result, owner, "judge-task", 0, "output", "worker output bytes\n")
	fileID := uuid.MustParse(result.CaseResults[0].OutputFile.ID)
	if err := service.ApplyResultContext(ctx, result); err != nil {
		t.Fatal(err)
	}

	var linked string
	if err := opened.DB.QueryRowContext(ctx, `SELECT parent_id FROM judge.artifacts WHERE id=$1 AND deleted_at IS NULL`, fileID.String()).Scan(&linked); err != nil {
		t.Fatalf("result artifact link was not committed: %v", err)
	}
	if linked != view.ID.String() {
		t.Fatalf("artifact parent %s, want %s", linked, view.ID)
	}
	var category, storedSlug string
	var storedOwner uuid.UUID
	if err := opened.DB.QueryRowContext(ctx, `SELECT category,owner_id,problem_slug FROM storage.files WHERE id=$1 AND deleted_at IS NULL`, fileID.String()).Scan(&category, &storedOwner, &storedSlug); err != nil {
		t.Fatalf("storage registry row was not committed: %v", err)
	}
	if category != "judge_artifact" || storedOwner != owner || storedSlug != "judge-task" {
		t.Fatalf("storage registry scope: category=%q owner=%s slug=%q", category, storedOwner, storedSlug)
	}
	var raw []byte
	if err := opened.DB.QueryRowContext(ctx, `SELECT data FROM judge.revisions WHERE id=$1 AND deleted_at IS NULL`, view.CurrentRevision.ID.String()).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored revisionRow
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	artifact := stored.Revision.CaseResults[0].Artifacts.Output
	if artifact == nil || artifact.FileID != fileID || artifact.Bytes != result.CaseResults[0].OutputFile.Bytes || artifact.Preview != "" {
		t.Fatalf("reference projection was not persisted without output bytes: %+v", artifact)
	}
	ownerID, problemID, slug, contestID, kind, recognized, err := service.ArtifactStorageScope(fileID)
	if err != nil || !recognized || ownerID != owner || problemID != view.ProblemID || slug != "judge-task" || contestID != uuid.Nil || kind != "output" {
		t.Fatalf("artifact SQL scope: owner=%s problem=%s slug=%q contest=%s kind=%q recognized=%v err=%v", ownerID, problemID, slug, contestID, kind, recognized, err)
	}

	inputFile, err := objects.Put(ctx, owner, "", "1\n", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	answerFile, err := objects.Put(ctx, owner, "", "2\n", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	temporary, err := service.Create(ctx, SubmissionInput{
		Actor: owner, Language: "python/3",
		Temporary: &TemporaryInput{TypeCode: "traditional", Source: "print(2)", Files: []TemporaryFile{{Name: "case.in", FileID: uuid.MustParse(inputFile.ID)}, {Name: "case.out", FileID: uuid.MustParse(answerFile.ID)}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	temporaryResult := JobResult{
		JobID: temporary.CurrentRevision.JobID.String(), RunID: temporary.CurrentRevision.RunID, Attempt: temporary.CurrentRevision.RevisionNo,
		Verdict: "accepted", Score: 100, CaseCount: 1,
		CaseResults: []CaseResult{{JobID: temporary.CurrentRevision.JobID.String(), RunID: temporary.CurrentRevision.RunID, CaseID: temporary.CurrentRevision.ExpectedCaseIDs[0], CaseNo: 1, Verdict: "accepted", Score: 100}},
	}
	temporaryResult.CaseResults[0].OutputFile = objects.artifacts.attach(&temporaryResult, owner, "", 0, "output", "temporary output\n")
	temporaryFileID := uuid.MustParse(temporaryResult.CaseResults[0].OutputFile.ID)
	if err := service.ApplyResultContext(ctx, temporaryResult); err != nil {
		t.Fatal(err)
	}
	ownerID, problemID, slug, contestID, kind, recognized, err = service.ArtifactStorageScope(temporaryFileID)
	if err != nil || !recognized || ownerID != owner || problemID != uuid.Nil || slug != "" || contestID != uuid.Nil || kind != "output" {
		t.Fatalf("temporary artifact SQL scope: owner=%s problem=%s slug=%q contest=%s kind=%q recognized=%v err=%v", ownerID, problemID, slug, contestID, kind, recognized, err)
	}
}
