package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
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

type sqlJudgeIdentities struct {
	accounts *auth.Service
	domains  *teamModel.Service
}

func (i sqlJudgeIdentities) IsAdmin(id uuid.UUID) bool { return i.accounts.IsAdmin(id) }
func (i sqlJudgeIdentities) IsTeamMember(team, id uuid.UUID) bool {
	return i.domains.IsMember(team, id)
}

type testObjects struct{}

func (testObjects) Put(_ context.Context, _ uuid.UUID, slug, content, _ string) (judge.StoredObject, error) {
	id := uuid.NewString()
	hash := sha256.Sum256([]byte(content))
	return judge.StoredObject{ID: id, ObjectKey: id, Category: "userdata", ProblemSlug: slug, SHA256: hex.EncodeToString(hash[:]), Bytes: int64(len(content))}, nil
}
func (testObjects) Record(string) (judge.StoredObject, bool)    { return judge.StoredObject{}, false }
func (testObjects) Get(context.Context, string) (string, error) { return "", storage.ErrNotFound }

type sqlJudgeArtifactAdapter struct{ service *storage.Service }

func artifactScope(scope judge.JudgeArtifactScope) storage.JudgeArtifactScope {
	return storage.JudgeArtifactScope{JobID: scope.JobID, RunID: scope.RunID, Attempt: scope.Attempt, CaseID: scope.CaseID, Kind: scope.Kind, SHA256: scope.SHA256}
}

func (a sqlJudgeArtifactAdapter) PrepareJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, size int64, scope judge.JudgeArtifactScope) (judge.StoredObject, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return judge.StoredObject{}, err
	}
	record, err := a.service.PrepareJudgeArtifact(ctx, parsed, owner, slug, size, artifactScope(scope))
	if err != nil {
		return judge.StoredObject{}, err
	}
	return judge.StoredObject{OwnerID: record.OwnerID, ID: record.ID, ObjectKey: record.ObjectKey, SHA256: record.Checksum, Bytes: record.Size, Category: string(record.Category), ProblemSlug: record.ProblemSlug}, nil
}

func (a sqlJudgeArtifactAdapter) RegisterJudgeArtifacts(ctx context.Context, tx *sql.Tx, records []judge.StoredObject) error {
	converted := make([]storage.FileRecord, 0, len(records))
	for _, record := range records {
		converted = append(converted, storage.FileRecord{ID: record.ID, ObjectKey: record.ObjectKey, Category: storage.JudgeArtifact, OwnerID: record.OwnerID, ProblemSlug: record.ProblemSlug, Checksum: record.SHA256, Size: record.Bytes})
	}
	return a.service.RegisterJudgeArtifacts(ctx, tx, converted)
}

func (a sqlJudgeArtifactAdapter) ReadJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, scope judge.JudgeArtifactScope, maxBytes int64) ([]byte, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return nil, err
	}
	return a.service.ReadJudgeArtifact(ctx, parsed, owner, slug, artifactScope(scope), maxBytes)
}

// judgeArtifactS3Fixture is an isolated S3-compatible endpoint. The API uses
// the real MinIO client for metadata checks and reads; this fixture only holds
// object bytes and worker metadata in memory.
func judgeArtifactS3Fixture(t *testing.T) (string, func(bucket, id string, scope storage.JudgeArtifactScope, data []byte)) {
	t.Helper()
	type object struct {
		data     []byte
		metadata map[string]string
	}
	var mu sync.Mutex
	objects := map[string]object{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.Trim(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if strings.Count(key, "/") == 0 {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/xml")
				if r.URL.Query().Has("location") {
					_, _ = io.WriteString(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
					return
				}
				_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
				return
			}
			if r.Method == http.MethodPut {
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			metadata := map[string]string{}
			for key, values := range r.Header {
				if strings.HasPrefix(strings.ToLower(key), "x-amz-meta-") && len(values) > 0 {
					metadata[strings.TrimPrefix(strings.ToLower(key), "x-amz-meta-")] = values[0]
				}
			}
			objects[key] = object{data: append([]byte(nil), data...), metadata: metadata}
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		case http.MethodHead, http.MethodGet:
			item, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(item.data)))
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			for name, value := range item.metadata {
				w.Header().Set("X-Amz-Meta-"+name, value)
			}
			if r.Method == http.MethodGet {
				_, _ = w.Write(item.data)
			}
		case http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unsupported fake S3 request: %s %s", r.Method, r.URL)
			http.Error(w, "unsupported", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	endpoint := strings.TrimPrefix(server.URL, "http://")
	seed := func(bucket, id string, scope storage.JudgeArtifactScope, data []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPut, server.URL+"/"+bucket+"/"+id, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Amz-Meta-Hsoj-Job-Id", scope.JobID)
		req.Header.Set("X-Amz-Meta-Hsoj-Run-Id", scope.RunID)
		req.Header.Set("X-Amz-Meta-Hsoj-Attempt", strconv.Itoa(scope.Attempt))
		req.Header.Set("X-Amz-Meta-Hsoj-Kind", scope.Kind)
		req.Header.Set("X-Amz-Meta-Hsoj-Sha256", scope.SHA256)
		if scope.CaseID != "" {
			req.Header.Set("X-Amz-Meta-Hsoj-Case-Id", scope.CaseID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("seed fake S3 artifact: %s", resp.Status)
		}
	}
	return endpoint, seed
}

func TestJudgeArtifactS3FixtureRoundTrip(t *testing.T) {
	endpoint, seed := judgeArtifactS3Fixture(t)
	mainBucket := "judge-files-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	artifactBucket := "judge-artifacts-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	objects, err := storage.NewWithJudgeArtifactStorage(endpoint, "fixture-access", "fixture-secret", mainBucket, artifactBucket, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner, id := uuid.New(), uuid.New()
	content := []byte(strings.Repeat("x", 2<<20) + "END")
	hash := sha256.Sum256(content)
	scope := storage.JudgeArtifactScope{JobID: uuid.NewString(), RunID: uuid.NewString(), Attempt: 1, CaseID: uuid.NewString(), Kind: "output", SHA256: hex.EncodeToString(hash[:])}
	seed(artifactBucket, id.String(), scope, content)
	record, err := objects.PrepareJudgeArtifact(context.Background(), id, owner, "fixture-problem", int64(len(content)), scope)
	if err != nil {
		t.Fatalf("MinIO StatObject did not validate worker upload: %v", err)
	}
	if err := objects.RegisterJudgeArtifacts(context.Background(), nil, []storage.FileRecord{record}); err != nil {
		t.Fatal(err)
	}
	got, err := objects.ReadJudgeArtifact(context.Background(), id, owner, "fixture-problem", scope, int64(len(content)))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("MinIO GET did not return exact bytes: bytes=%d err=%v", len(got), err)
	}
}

type sqlContestProblemStore struct {
	*problem.Service
	domains *teamModel.Service
}

func (s sqlContestProblemStore) ContestInputs(actor, id uuid.UUID, slug string) (problem.ProblemDetail, problem.TestDataRevision, error) {
	if err := s.domains.CheckContestSubmission(actor, id, slug, time.Now().UTC()); err != nil {
		return problem.ProblemDetail{}, problem.TestDataRevision{}, err
	}
	return s.PublishedInputs(actor, slug)
}

func TestSQLJudgeOutboxAndScoringSurviveRestart(t *testing.T) {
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
	owner, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "judge owner")
	if err != nil {
		t.Fatal(err)
	}
	domains := teamModel.NewService(accounts)
	if err := domains.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	problems := problem.NewService(sqlProblemIdentities{accounts, domains})
	if err := problems.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	slug := "judge-" + uuid.NewString()
	detail, err := problems.CreateProblem(owner.ID, problem.ProblemInput{Slug: slug, TypeCode: "traditional", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "SQL scoring"}}, Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 120_000, MemoryLimitKB: 262144})
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Languages) != 3 || detail.Languages[0].Ref() != "cpp/14" || detail.Languages[1].Ref() != "cpp/17" || detail.Languages[2].Ref() != "cpp/20" {
		t.Fatalf("default languages not persisted: %+v", detail.Languages)
	}
	if _, err := publishStatement(problems, owner.ID, slug, detail.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	if _, err := publishDataset(problems, owner.ID, slug, datasetInput{TypeCode: "traditional", Groups: []problem.DraftGroup{{Name: "full", ScoringType: "sum", Score: 200, Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}}}}, Reason: "publish data"}); err != nil {
		t.Fatal(err)
	}
	endpoint, seedArtifact := judgeArtifactS3Fixture(t)
	mainBucket := "judge-files-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	artifactBucket := "judge-artifacts-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Setenv("JUDGE_ARTIFACT_BUCKET", artifactBucket)
	openArtifactStorage := func() *storage.Service {
		objects, err := storage.NewWithJudgeArtifactStorage(endpoint, "fixture-access", "fixture-secret", mainBucket, os.Getenv("JUDGE_ARTIFACT_BUCKET"), "", "", false, db.DB)
		if err != nil {
			t.Fatal(err)
		}
		return objects
	}
	open := func() *judge.Service {
		s := judge.NewService(sqlContestProblemStore{problems, domains}, sqlJudgeIdentities{accounts, domains})
		s.SetContestVisibilitySource(domains)
		s.SetObjectStore(testObjects{})
		s.SetArtifactStore(sqlJudgeArtifactAdapter{service: openArtifactStorage()})
		s.SetStorageInfo(endpoint, mainBucket, false)
		if err := s.UseDatabase(db.DB); err != nil {
			t.Fatal(err)
		}
		return s
	}
	first, second := open(), open()
	ctx := context.Background()
	request := judge.SubmissionInput{Actor: owner.ID, ProblemSlug: slug, Language: "cpp/17", SourceText: "int main(){}", IdempotencyKey: uuid.NewString()}
	view, err := first.Create(ctx, request, func(context.Context, judge.Job) error { t.Fatal("publish before database commit"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	replay, err := second.Create(ctx, request, nil)
	if err != nil || replay.ID != view.ID {
		t.Fatalf("persistent idempotency failed: %v", err)
	}
	unavailable := errors.New("queue unavailable")
	if err := second.DispatchJobs(ctx, func(context.Context, []judge.Job) error { return unavailable }); !errors.Is(err, unavailable) {
		t.Fatal("failed publish disappeared")
	}
	var sent judge.Job
	count := 0
	if err := open().DispatchJobs(ctx, func(_ context.Context, jobs []judge.Job) error {
		if len(jobs) != 1 {
			t.Fatalf("outbox batch has %d jobs", len(jobs))
		}
		count += len(jobs)
		sent = jobs[0]
		var exists bool
		if err := db.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM judge.submissions WHERE id=$1)`, view.ID.String()).Scan(&exists); err != nil || !exists {
			t.Fatal("queue saw an uncommitted submission")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count != 1 || sent.JobID != view.CurrentRevision.JobID.String() {
		t.Fatalf("outbox count=%d", count)
	}
	if sent.Language != "cpp" || sent.LanguageVersion != "17" {
		t.Fatalf("selected version did not reach job: %+v", sent)
	}

	if sent.Limits.CPUMs != 120_000 || sent.Limits.WallMs != 240_000 {
		t.Fatal("long time limit did not reach queued job")
	}
	live := judge.JobProgress{JobID: sent.JobID, RunID: sent.RunID, Attempt: 1, Phase: judge.ProgressCompiling}
	if err := first.ApplyProgress("1-1", live); err != nil {
		t.Fatal(err)
	}
	live.Phase = judge.ProgressCompiled
	if err := open().ApplyProgress("1-2", live); err != nil {
		t.Fatal(err)
	}
	compiled, err := second.View(owner.ID, view.ID)
	if err != nil || compiled.CurrentRevision.CompilationFinishedAt == nil || compiled.CurrentRevision.CompilationStatus != "succeeded" {
		t.Fatal("compilation checkpoint did not survive restart", err)
	}
	live.Phase = judge.ProgressCaseStarted
	live.Case = &judge.CaseProgress{CaseID: sent.Tests[0].CaseID, CaseNo: 1}
	if err := second.ApplyProgress("1-3", live); err != nil {
		t.Fatal(err)
	}
	snapshot, err := open().View(owner.ID, view.ID)
	if err != nil || snapshot.CurrentRevision.Progress == nil || snapshot.CurrentRevision.Progress.Total != 1 || snapshot.CurrentRevision.CaseResults[0].Status != "running" {
		t.Fatalf("live snapshot lost on restart: %+v %v", snapshot.CurrentRevision, err)
	}
	live.Phase = judge.ProgressCaseFinished
	live.Case.Verdict = "accepted"
	live.Case.Score = 100
	if err := open().ApplyProgress("1-4", live); err != nil {
		t.Fatal(err)
	}
	snapshot, err = open().View(owner.ID, view.ID)
	if err != nil || snapshot.CurrentRevision.Score != 200 || snapshot.CurrentRevision.Progress.Completed != 1 {
		t.Fatal("live scoring did not persist")
	}
	output := []byte(strings.Repeat("x", 2<<20) + "END")
	outputHash := sha256.Sum256(output)
	outputSHA := hex.EncodeToString(outputHash[:])
	outputID := uuid.NewString()
	outputScope := storage.JudgeArtifactScope{JobID: sent.JobID, RunID: sent.RunID, Attempt: 1, CaseID: sent.Tests[0].CaseID, Kind: "output", SHA256: outputSHA}
	seedArtifact(artifactBucket, outputID, outputScope, output)
	results := judge.JobResult{JobID: sent.JobID, RunID: sent.RunID, Attempt: 1, CaseCount: 1, Verdict: "accepted", Score: 100, CaseResults: []judge.CaseResult{{JobID: sent.JobID, RunID: sent.RunID, CaseID: sent.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, OutputFile: &judge.ArtifactRef{ID: outputID, Bytes: int64(len(output)), SHA256: outputSHA}}}}
	bad := results
	bad.RunID = "wrong-run"
	if err := open().ApplyResult(bad); !errors.Is(err, judge.ErrInvalidSubmission) && !errors.Is(err, judge.ErrInvalidArtifactReference) {
		t.Fatal("mismatched run accepted")
	}
	if err := open().ApplyResult(results); err != nil {
		t.Fatal(err)
	}
	current, err := second.View(owner.ID, view.ID)
	if err != nil || current.CurrentRevision.Score != 200 || current.CurrentRevision.MaxScore == nil || *current.CurrentRevision.MaxScore != 200 {
		t.Fatalf("scoring snapshot lost across restart: %+v %v", current.CurrentRevision, err)
	}
	artifact := current.CurrentRevision.CaseResults[0].Artifacts.Output
	if artifact == nil || artifact.Bytes != int64(len(output)) || artifact.FileID.String() != outputID {
		t.Fatal("large output metadata did not persist across service instances")
	}
	fullOutput, err := sqlJudgeArtifactAdapter{service: openArtifactStorage()}.ReadJudgeArtifact(ctx, outputID, owner.ID, slug, judge.JudgeArtifactScope{JobID: outputScope.JobID, RunID: outputScope.RunID, Attempt: outputScope.Attempt, CaseID: outputScope.CaseID, Kind: outputScope.Kind, SHA256: outputScope.SHA256}, int64(len(output)))
	if err != nil || !bytes.Equal(fullOutput, output) {
		t.Fatalf("exact worker output bytes did not survive S3 PUT/GET: bytes=%d err=%v", len(fullOutput), err)
	}
	files, err := open().CaseFiles(owner.ID, view.ID, view.CurrentRevision.ID, sent.Tests[0].CaseID)
	if err != nil || len(files) != 3 {
		t.Fatalf("case file descriptors did not survive SQL reload: %+v %v", files, err)
	}
	for _, file := range files {
		if file.Kind == "input" && (file.Inline == nil || *file.Inline != "1") {
			t.Fatal("pinned inline input was not available to the authorized preview handler")
		}
		if file.Kind == "output" && (file.Artifact.Bytes != int64(len(output)) || file.Artifact.FileID.String() != outputID) {
			t.Fatal("output metadata did not survive SQL reload")
		}
	}
	stats, statuses, err := open().ProblemReadStats(owner.ID, []uuid.UUID{detail.ID})
	if err != nil || stats[detail.ID].SubmissionCount != 1 || stats[detail.ID].AcceptedCount != 1 || statuses[detail.ID] != "solved" {
		t.Fatal("scoped statistics lost current result", stats, statuses, err)
	}
	finished := *current.CurrentRevision.FinishedAt
	if err := first.ApplyResult(results); err != nil {
		t.Fatal(err)
	}
	current, err = second.View(owner.ID, view.ID)
	if err != nil || !current.CurrentRevision.FinishedAt.Equal(finished) {
		t.Fatal("replayed result rewrote history")
	}
	// A later publication must drive new submissions and rejudges after SQL reload.
	latest, err := publishDataset(problems, owner.ID, slug, datasetInput{ExpectedVersion: 1, TypeCode: "traditional", Reason: "correct subtask score", Groups: []problem.DraftGroup{{Name: "full", ScoringType: "sum", Score: 10, Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, getter := range []func() (problem.TestDataRevision, error){
		func() (problem.TestDataRevision, error) { return problems.LatestPublishedTestData(owner.ID, slug) },
		func() (problem.TestDataRevision, error) { return problems.SystemLatestPublishedTestData(slug) },
	} {
		data, err := getter()
		if err != nil || data.ID != latest.PublishedRevisionID || data.Groups[0].Score != 10 {
			t.Fatal("SQL reload selected stale test data")
		}
	}
	newRequest := request
	newRequest.IdempotencyKey = uuid.NewString()
	fresh, err := open().Create(ctx, newRequest, nil)
	if err != nil || fresh.CurrentRevision.TestdataRevisionID != latest.PublishedRevisionID {
		t.Fatal("new submission used old scoring after SQL reload")
	}
	if _, err := second.Rejudge(ctx, owner.ID, view.ID, "rejudge", nil); err != nil {
		t.Fatal(err)
	}
	stats, statuses, err = open().ProblemReadStats(owner.ID, []uuid.UUID{detail.ID})
	if err != nil || len(stats) != 0 || len(statuses) != 0 {
		t.Fatal("rejudge counted an obsolete accepted revision", stats, statuses, err)
	}
	current, err = open().View(owner.ID, view.ID)
	if err != nil || len(current.Revisions) != 2 || current.CurrentRevision.RevisionNo != 2 {
		t.Fatal("rejudge history lost")
	}
	if current.CurrentRevision.TestdataRevisionID != latest.PublishedRevisionID || current.Revisions[0].TestdataRevisionID == latest.PublishedRevisionID {
		t.Fatal("rejudge did not use latest data while preserving the previous run")
	}
	if files, err := open().CaseFiles(owner.ID, view.ID, view.CurrentRevision.ID, sent.Tests[0].CaseID); err != nil || len(files) != 3 {
		t.Fatal("rejudge made the original testcase files unavailable")
	}
	queuedRejudges := map[string]bool{fresh.CurrentRevision.JobID.String(): true, current.CurrentRevision.JobID.String(): true}
	if err := accounts.SetRole(owner.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	events, stopEvents, err := first.Subscribe(owner.ID, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer stopEvents()
	count, err = first.RejudgeProblem(ctx, owner.ID, slug, "rejudge all SQL submissions")
	if err != nil || count != 2 {
		t.Fatalf("persistent batch: count=%d err=%v", count, err)
	}
	select {
	case event := <-events:
		if event.Type != "submission.rejudge_queued" {
			t.Fatal("wrong post-commit batch event")
		}
	default:
		t.Fatal("committed batch did not notify existing viewers")
	}
	for _, id := range []uuid.UUID{view.ID, fresh.ID} {
		current, err := open().View(owner.ID, id)
		if err != nil || current.CurrentRevision.TestdataRevisionID != latest.PublishedRevisionID {
			t.Fatal("batch revision missing across service instances")
		}
		queuedRejudges[current.CurrentRevision.JobID.String()] = true
	}

	// Empty lists stay empty across service instances and reject both entry
	// points without storing submissions/outbox rows. Restoration is audited.
	if _, err := problems.ProblemMetaUpdateRequest(owner.ID, slug, problem.ProblemMetaUpdate{Languages: &[]problem.ProblemLanguage{}}); err != nil {
		t.Fatal(err)
	}
	reloaded := problem.NewService(sqlProblemIdentities{accounts, domains})
	if err := reloaded.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	disabled, err := reloaded.Problem(owner.ID, slug)
	if err != nil || len(disabled.Languages) != 0 {
		t.Fatalf("empty list regained defaults: %+v %v", disabled.Languages, err)
	}
	if published, ok := problem.PublishedDetail(disabled); !ok || len(published.Languages) == 0 {
		t.Fatal("saving a language draft changed the published configuration")
	}
	if _, err := publishStatement(reloaded, owner.ID, slug, disabled.CurrentRevisionID, "publish disabled languages"); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"cpp/14", "cpp/17", "cpp/20", "python/3", "go"} {
		request.Language, request.IdempotencyKey = ref, uuid.NewString()
		if _, err := second.Create(ctx, request, nil); !errors.Is(err, judge.ErrUnsupportedLanguage) {
			t.Fatalf("disabled submission %s: %v", ref, err)
		}
		if _, _, err := second.RunSample(ctx, judge.SampleRunRequest{Actor: owner.ID, ProblemSlug: slug, Language: ref, Source: "int main(){}"}, nil); !errors.Is(err, judge.ErrUnsupportedLanguage) {
			t.Fatalf("disabled IDE run %s: %v", ref, err)
		}
	}
	var submissions int
	if err := db.DB.QueryRow(`SELECT count(*) FROM judge.submissions WHERE data->'submission'->>'problemSlug'=$1`, slug).Scan(&submissions); err != nil || submissions != 2 {
		t.Fatalf("rejected submissions changed SQL rows: %d %v", submissions, err)
	}
	editorBeforeRestore, err := reloaded.Editor(owner.ID, slug)
	if err != nil {
		t.Fatal(err)
	}
	restoredDraft, err := reloaded.RestoreEditor(owner.ID, slug, detail.CurrentRevisionID, editorBeforeRestore.Version, []string{"metadata"}, "restore published language list")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(reloaded, owner.ID, slug, restoredDraft.RevisionID, "publish restored language list"); err != nil {
		t.Fatal(err)
	}
	restored, err := reloaded.Problem(owner.ID, slug)
	if err != nil || len(restored.Languages) != 3 {
		t.Fatalf("language history restoration failed: %+v %v", restored.Languages, err)
	}

	// Queue publication batches committed submissions, never waits for results,
	// and leaves every outbox row retryable if the publisher reports a failure.
	expected := queuedRejudges
	for range 65 {
		request.Language, request.IdempotencyKey = "cpp/17", uuid.NewString()
		next, err := first.Create(ctx, request, nil)
		if err != nil {
			t.Fatal(err)
		}
		expected[next.CurrentRevision.JobID.String()] = true
	}
	failedCalls := 0
	if err := second.DispatchJobs(ctx, func(_ context.Context, jobs []judge.Job) error {
		failedCalls++
		if len(jobs) != 64 {
			t.Fatalf("first batch has %d jobs", len(jobs))
		}
		return unavailable
	}); !errors.Is(err, unavailable) || failedCalls != 1 {
		t.Fatal("failed batch did not remain retryable")
	}
	batchSizes := []int{}
	seen := map[string]bool{}
	if err := open().DispatchJobs(ctx, func(_ context.Context, jobs []judge.Job) error {
		batchSizes = append(batchSizes, len(jobs))
		for _, job := range jobs {
			if !expected[job.JobID] || seen[job.JobID] || len(job.Tests) != 1 {
				t.Fatal("batch lost or duplicated committed work")
			}
			seen[job.JobID] = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 69 || len(batchSizes) != 2 || batchSizes[0] != 64 || batchSizes[1] != 5 {
		t.Fatalf("published=%d batches=%v", len(seen), batchSizes)
	}
	if err := open().DispatchJobs(ctx, func(context.Context, []judge.Job) error {
		t.Error("published batch was replayed after service restart")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Exercise the real filtered SQL feed and stable CSP projection across instances.
	now := time.Now().UTC()
	contest, err := domains.CreateContest(owner.ID, teamModel.ContestInput{Name: "SQL CSP", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: teamModel.FormatCSP, Grants: []teamModel.ContestGrant{{SubjectKind: "sitewide", Permission: "view", Effect: "allow"}}, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 200}}})
	if err != nil {
		t.Fatal(err)
	}
	statsBefore, statesBefore, err := open().ProblemReadStats(owner.ID, []uuid.UUID{detail.ID})
	if err != nil {
		t.Fatal(err)
	}
	practiceBefore, _ := json.Marshal([]any{statsBefore, statesBefore})
	entrant, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "contest entrant")
	if err != nil {
		t.Fatal(err)
	}
	contestRequest := request
	contestRequest.Actor = entrant.ID
	contestRequest.ContestID = contest.ID
	contestRequest.DefaultOpen = true
	contestRequest.IdempotencyKey = uuid.NewString()
	sealed, err := open().Create(ctx, contestRequest, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sealed.TeamID != uuid.Nil || sealed.CurrentRevision.IsOpenSource {
		t.Fatal("SQL contest submission is not private/personal")
	}
	progress := judge.JobProgress{JobID: sealed.CurrentRevision.JobID.String(), RunID: sealed.CurrentRevision.RunID, Attempt: 1, Phase: judge.ProgressCompiled}
	if err := open().ApplyProgress("600-1", progress); err != nil {
		t.Fatal(err)
	}
	before, err := open().View(entrant.ID, sealed.ID)
	if err != nil || before.CurrentRevision.CompilationStatus != "succeeded" {
		t.Fatal("SQL compile checkpoint missing", err)
	}
	beforeJSON, _ := json.Marshal(before)
	_, contestData, err := problems.PublishedInputs(owner.ID, slug)
	if err != nil {
		t.Fatal(err)
	}
	progress.Phase = judge.ProgressCaseStarted
	progress.Case = &judge.CaseProgress{CaseID: contestData.Groups[0].Cases[0].ID.String(), CaseNo: 1}
	if err := open().ApplyProgress("600-2", progress); err != nil {
		t.Fatal(err)
	}
	terminal := judge.JobResult{JobID: progress.JobID, RunID: progress.RunID, Attempt: 1, Verdict: "accepted", Score: 100, CaseCount: 1, TotalTimeMS: 123, CaseResults: []judge.CaseResult{{JobID: progress.JobID, RunID: progress.RunID, CaseID: progress.Case.CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: 123}}}
	if err := open().ApplyResult(terminal); err != nil {
		t.Fatal(err)
	}
	after, err := open().View(entrant.ID, sealed.ID)
	if err != nil {
		t.Fatal(err)
	}
	afterJSON, _ := json.Marshal(after)
	if string(beforeJSON) != string(afterJSON) {
		t.Fatal("SQL result completion changed sealed CSP representation")
	}
	statsAfter, statesAfter, err := open().ProblemReadStats(owner.ID, []uuid.UUID{detail.ID})
	if err != nil {
		t.Fatal(err)
	}
	practiceAfter, _ := json.Marshal([]any{statsAfter, statesAfter})
	if string(practiceAfter) != string(practiceBefore) {
		t.Fatal("SQL contest completion changed ordinary problem statistics")
	}
	feed := open().ContestSubmissions(contest.ID)
	if len(feed) != 1 || feed[0].ID != sealed.ID || feed[0].TotalTimeMS != 123 || feed[0].Status != judge.SubmissionStatusDone || feed[0].Score != 10 {
		t.Fatalf("scoped SQL scoreboard feed: %+v", feed)
	}
	page, total, err := open().ListPaged(entrant.ID, judge.SubmissionQuery{ContestID: contest.ID, Page: 1, PageSize: 1})
	if err != nil || total != 1 || len(page) != 1 || page[0].ID != sealed.ID || page[0].CurrentRevision.CompilationStatus != "succeeded" {
		t.Fatalf("scoped SQL contest page: %+v %d %v", page, total, err)
	}
	manager, err := open().View(owner.ID, sealed.ID)
	if err != nil || manager.ResultVisibility != "full" || manager.CurrentRevision.TotalTimeMS != 123 {
		t.Fatal("contest editor could not read full results", err)
	}
	end := time.Now().UTC().Add(-time.Second)
	if _, err := domains.UpdateContest(owner.ID, contest.ID, teamModel.ContestUpdate{EndsAt: &end, Reason: "complete SQL fixture"}); err != nil {
		t.Fatal(err)
	}
	revealed, err := open().View(entrant.ID, sealed.ID)
	if err != nil || revealed.ResultVisibility != "aggregate" || revealed.CurrentRevision.TotalTimeMS != 123 || revealed.CurrentRevision.Score != 10 || len(revealed.CurrentRevision.CaseResults) != 0 {
		t.Fatal("SQL contest end did not reveal aggregate results", err)
	}

}
