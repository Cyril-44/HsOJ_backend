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

// This test exercises preview-only result persistence through the real SQL
// transaction. It is restricted to disposable hsoj_ci_* databases.
func TestSQLResultPersistsPerCasePreviewsWithoutArtifactLinks(t *testing.T) {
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
	output := strings.Repeat("o", 1024) + "trailing output\n"
	result.CaseResults[0].OutputPreview = &CaseArtifactPreview{Preview: output[:1024], Bytes: int64(len(output)), Truncated: true}
	if err := service.ApplyResultContext(ctx, result); err != nil {
		t.Fatal(err)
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
	if artifact == nil || artifact.FileID != uuid.Nil || artifact.Bytes != int64(len(output)) || artifact.Preview != output[:1024] || !artifact.Truncated {
		t.Fatalf("preview-only result was not persisted: %+v", artifact)
	}
	var artifactCount int
	if err := opened.DB.QueryRowContext(ctx, `SELECT count(*) FROM judge.artifacts WHERE parent_id=$1 AND deleted_at IS NULL`, view.ID.String()).Scan(&artifactCount); err != nil || artifactCount != 0 {
		t.Fatalf("per-case artifact links persisted: count=%d err=%v", artifactCount, err)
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
	temporaryResult.CaseResults[0].OutputPreview = &CaseArtifactPreview{Preview: "temporary output\n", Bytes: int64(len("temporary output\n"))}
	if err := service.ApplyResultContext(ctx, temporaryResult); err != nil {
		t.Fatal(err)
	}
}
