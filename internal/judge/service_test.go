package judge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/problem"
)

func boolPointer(value bool) *bool { return &value }

// fakeObjectStore is the in-memory materialization backend for fixtures:
// Put mints uuid-keyed objects, Record reuses them, Get reads them back.
type fakeObjectStore struct {
	mu        sync.Mutex
	objects   map[string]StoredObject
	contents  map[string]string
	artifacts *fakeJudgeArtifactStore
}

func newFakeObjectStore() *fakeObjectStore {
	return &fakeObjectStore{objects: map[string]StoredObject{}, contents: map[string]string{}, artifacts: newFakeJudgeArtifactStore()}
}

func (f *fakeObjectStore) PrepareJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, size int64, scope JudgeArtifactScope) (StoredObject, error) {
	return f.artifacts.PrepareJudgeArtifact(ctx, id, owner, slug, size, scope)
}
func (f *fakeObjectStore) RegisterJudgeArtifacts(ctx context.Context, tx *sql.Tx, records []StoredObject) error {
	return f.artifacts.RegisterJudgeArtifacts(ctx, tx, records)
}
func (f *fakeObjectStore) ReadJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, scope JudgeArtifactScope, maxBytes int64) ([]byte, error) {
	return f.artifacts.ReadJudgeArtifact(ctx, id, owner, slug, scope, maxBytes)
}

func setCaseArtifact(s *Service, result *JobResult, owner uuid.UUID, slug string, index int, kind, content string) {
	ref := s.artifactStore.(*fakeObjectStore).artifacts.attach(result, owner, slug, index, kind, content)
	item := &result.CaseResults[index]
	preview := &CaseArtifactPreview{Preview: content, Bytes: int64(len(content)), Truncated: len(content) > artifactPreviewLimit}
	switch kind {
	case "output":
		item.OutputFile = ref
		item.OutputPreview = preview
	case "feed":
		item.FeedFile = ref
		item.FeedPreview = preview
	case "stageAOutput":
		item.StageAOutputFile = ref
		item.StageAOutputPreview = preview
	case "stderr":
		item.StderrFile = ref
		item.StderrPreview = preview
	case "checkerOutput":
		item.CheckerOutputFile = ref
		item.CheckerOutputPreview = preview
	}
}

func setCompileArtifact(s *Service, result *JobResult, owner uuid.UUID, slug, content string) {
	result.CompileFile = s.artifactStore.(*fakeObjectStore).artifacts.attach(result, owner, slug, -1, "compileOutput", content)
}

func readTestArtifact(t *testing.T, s *Service, actor uuid.UUID, slug string, artifact *Artifact) []byte {
	t.Helper()
	f := s.artifactStore.(*fakeObjectStore).artifacts
	f.mu.Lock()
	scope, ok := f.scopes[artifact.FileID.String()]
	f.mu.Unlock()
	if !ok {
		t.Fatalf("missing test artifact %s", artifact.FileID)
	}
	data, err := f.ReadJudgeArtifact(context.Background(), artifact.FileID.String(), actor, slug, scope, 512<<20)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// fakeJudgeArtifactStore models immutable worker uploads and their run scope.
type fakeJudgeArtifactStore struct {
	mu       sync.Mutex
	objects  map[string]StoredObject
	contents map[string][]byte
	scopes   map[string]JudgeArtifactScope
	failures map[string]int
}

func newFakeJudgeArtifactStore() *fakeJudgeArtifactStore {
	return &fakeJudgeArtifactStore{objects: map[string]StoredObject{}, contents: map[string][]byte{}, scopes: map[string]JudgeArtifactScope{}, failures: map[string]int{}}
}

func (f *fakeJudgeArtifactStore) put(owner uuid.UUID, slug string, scope JudgeArtifactScope, content string) *ArtifactRef {
	id := uuid.NewString()
	sum := sha256.Sum256([]byte(content))
	ref := &ArtifactRef{ID: id, Bytes: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}
	scope.SHA256 = ref.SHA256
	f.mu.Lock()
	f.contents[id] = []byte(content)
	f.scopes[id] = scope
	f.objects[id] = StoredObject{OwnerID: owner, ID: id, ObjectKey: id, SHA256: ref.SHA256, Bytes: ref.Bytes, Category: "userdata", ProblemSlug: slug}
	f.mu.Unlock()
	return ref
}

func (f *fakeJudgeArtifactStore) PrepareJudgeArtifact(_ context.Context, id string, owner uuid.UUID, slug string, size int64, scope JudgeArtifactScope) (StoredObject, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures[id] > 0 {
		f.failures[id]--
		return StoredObject{}, errors.New("temporary fake artifact metadata outage")
	}
	obj, ok := f.objects[id]
	if !ok || obj.OwnerID != owner || obj.ProblemSlug != slug || obj.Bytes != size || f.scopes[id] != scope {
		return StoredObject{}, ErrInvalidArtifactReference
	}
	return obj, nil
}

func (f *fakeJudgeArtifactStore) failNextPrepare(id string) {
	f.mu.Lock()
	f.failures[id]++
	f.mu.Unlock()
}

func (f *fakeJudgeArtifactStore) RegisterJudgeArtifacts(_ context.Context, _ *sql.Tx, _ []StoredObject) error {
	return nil
}

func (f *fakeJudgeArtifactStore) ReadJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, scope JudgeArtifactScope, maxBytes int64) ([]byte, error) {
	f.mu.Lock()
	size := int64(len(f.contents[id]))
	f.mu.Unlock()
	obj, err := f.PrepareJudgeArtifact(ctx, id, owner, slug, size, scope)
	if err != nil || obj.Bytes > maxBytes {
		return nil, ErrInvalidArtifactReference
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.contents[id]...), nil
}

func (f *fakeJudgeArtifactStore) attach(result *JobResult, owner uuid.UUID, slug string, caseIndex int, kind, content string) *ArtifactRef {
	scope := JudgeArtifactScope{JobID: result.JobID, RunID: result.RunID, Attempt: result.Attempt, Kind: kind}
	if caseIndex >= 0 {
		scope.CaseID = result.CaseResults[caseIndex].CaseID
	}
	return f.put(owner, slug, scope, content)
}

func (f *fakeObjectStore) Put(_ context.Context, owner uuid.UUID, slug string, content, _ string) (StoredObject, error) {
	id := uuid.NewString()
	sum := sha256.Sum256([]byte(content))
	object := StoredObject{
		OwnerID: owner, ID: id, ObjectKey: id, SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(content)),
		Category: "userdata", ProblemSlug: slug,
	}
	f.mu.Lock()
	f.objects[id] = object
	f.contents[id] = content
	f.mu.Unlock()
	return object, nil
}

// seedTestdata registers a pre-uploaded testdata file bound to a slug, as
// the authoring test-asset store would produce.
func (f *fakeObjectStore) seedTestdata(slug, content string) StoredObject {
	id := uuid.NewString()
	sum := sha256.Sum256([]byte(content))
	object := StoredObject{
		ID: id, ObjectKey: id, SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(content)),
		Category: "testdata", ProblemSlug: slug,
	}
	f.mu.Lock()
	f.objects[id] = object
	f.contents[id] = content
	f.mu.Unlock()
	return object
}

func (f *fakeObjectStore) Record(fileID string) (StoredObject, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	object, ok := f.objects[fileID]
	return object, ok
}

func (f *fakeObjectStore) Get(_ context.Context, fileID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	content, ok := f.contents[fileID]
	if !ok {
		return "", fmt.Errorf("object %s not found", fileID)
	}
	return content, nil
}

// testIdentities wraps the auth directory with an in-test team-membership
// registry so IdentityStore can be satisfied without the deleted legacy
// auth team registry (production resolves membership via domain service).
type testIdentities struct {
	*auth.Service
	members map[uuid.UUID]map[uuid.UUID]struct{}
}

func newTestIdentities(service *auth.Service) *testIdentities {
	return &testIdentities{Service: service, members: map[uuid.UUID]map[uuid.UUID]struct{}{}}
}

func (i *testIdentities) IsTeamMember(teamID, userID uuid.UUID) bool {
	_, ok := i.members[teamID][userID]
	return ok
}

func (i *testIdentities) AddTeamMember(teamID, userID uuid.UUID) {
	if i.members[teamID] == nil {
		i.members[teamID] = map[uuid.UUID]struct{}{}
	}
	i.members[teamID][userID] = struct{}{}
}

func newJudgeFixture(t *testing.T) (*Service, *problem.Service, *testIdentities, uuid.UUID, uuid.UUID, []string, *fakeObjectStore) {
	t.Helper()
	identities := newTestIdentities(auth.New("access", "refresh", time.Minute, time.Hour))
	problems := problem.NewService()
	// Bootstrap sink: the first registered user becomes the site admin, so
	// fixtures register a sacrificial user first to keep the real actors on
	// ordinary roles.
	if _, _, err := identities.Register("judge-bootstrap@example.com", "password1234", "Bootstrap"); err != nil {
		t.Fatal(err)
	}
	owner, _, err := identities.Register("judge-owner@example.com", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	created, err := problems.CreateProblem(owner.ID, problem.ProblemInput{
		Slug: "judge-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Judge task"}}, TypeCode: "traditional",
		Languages: append(problem.DefaultProblemLanguages(), problem.ProblemLanguage{Language: "python", Version: "3"}, problem.ProblemLanguage{Language: "go"}),
		Grants:    []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	published, err := publishStatement(problems, owner.ID, "judge-task", created.CurrentRevision.ID, "publish judge fixture")
	if err != nil {
		t.Fatal(err)
	}
	publishedResult, err := publishDataset(problems, owner.ID, "judge-task", datasetInput{
		TypeCode: "traditional", SubtaskMode: false,
		Groups: []problem.DraftGroup{{
			Name: "samples", ScoringType: "sum", Score: 100,
			Cases: []problem.DraftCase{
				{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}},
				{Type: "traditional", Input: problem.Asset{Text: "3"}, ExpectedOutput: problem.Asset{Text: "4"}},
			},
		}},
		Reason: "publish judge testdata",
	})
	if err != nil {
		t.Fatal(err)
	}
	publishedTestdata, err := problems.TestDataRevision(owner.ID, "judge-task", publishedResult.PublishedRevisionID.String())
	if err != nil {
		t.Fatal(err)
	}
	caseIDs := make([]string, 0, 2)
	for _, group := range publishedTestdata.Groups {
		for _, testCase := range group.Cases {
			caseIDs = append(caseIDs, testCase.ID.String())
		}
	}
	objects := newFakeObjectStore()
	// Mirror the production authoring path: inline test assets materialize
	// into problem-bound files, so snapshots carry fileId references (the
	// shape the artifact preview must handle since the draft workspace).
	problems.SetTestAssetStore(func(actor uuid.UUID, slug string, asset problem.Asset) (problem.Asset, error) {
		if asset.FileID != uuid.Nil {
			if _, ok := objects.Record(asset.FileID.String()); !ok {
				return problem.Asset{}, problem.ErrInvalidInput
			}
			return asset, nil
		}
		if asset.Text == "" && !asset.ForceObject {
			return asset, nil
		}
		object := objects.seedTestdata(slug, asset.Text)
		return problem.Asset{FileID: uuid.MustParse(object.ID)}, nil
	})
	service := NewService(problems, identities)
	service.SetObjectStore(objects)
	service.SetArtifactStore(objects)
	service.SetStorageInfo("192.168.0.107:9000", "hsoj-files", false)
	return service, problems, identities, owner.ID, published.CurrentRevision.ID, caseIDs, objects
}

// capturePublisher records published jobs for protocol assertions.
func capturePublisher(jobs *[]Job) JobPublisher {
	return func(_ context.Context, job Job) error {
		*jobs = append(*jobs, job)
		return nil
	}
}

func TestSubmissionMaterializationHistoryAndCodePermissions(t *testing.T) {
	service, _, identities, ownerID, _, caseIDs, objects := newJudgeFixture(t)
	teamID := uuid.New()
	identities.AddTeamMember(teamID, ownerID)
	var jobs []Job
	created, err := service.Create(context.Background(), SubmissionInput{
		Actor: ownerID, TeamID: teamID, ProblemSlug: "judge-task", Language: "go",
		SourceText: "package main\nfunc main(){}\n", OpenSource: boolPointer(false),
		IdempotencyKey: "create-once",
	}, capturePublisher(&jobs))
	if err != nil {
		t.Fatal(err)
	}
	if created.Source == nil || *created.Source != "package main\nfunc main(){}\n" || created.CodePermission != "owner" {
		t.Fatalf("subject cannot access internal code: %#v", created)
	}
	peer, _, err := identities.Register("judge-peer@example.com", "password1234", "Peer")
	if err != nil {
		t.Fatal(err)
	}
	identities.AddTeamMember(teamID, peer.ID)
	peerView, err := service.View(peer.ID, created.ID)
	if !errors.Is(err, ErrSubmissionForbidden) || peerView.SourceAvailable {
		t.Fatalf("team membership exposed private code: %v", err)
	}
	if len(created.Revisions) != 1 || created.Revisions[0].CaseResults != nil {
		t.Fatalf("unexpected initial revision: %#v", created.Revisions)
	}
	replayed, err := service.Create(context.Background(), SubmissionInput{
		Actor: ownerID, TeamID: teamID, ProblemSlug: "judge-task", Language: "go",
		SourceText: "package main\nfunc main(){}\n", OpenSource: boolPointer(false),
		IdempotencyKey: "create-once",
	}, capturePublisher(&jobs))
	if err != nil || replayed.ID != created.ID || replayed.CurrentRevision.JobID != created.CurrentRevision.JobID {
		t.Fatalf("idempotency replay: %#v %v", replayed, err)
	}

	// The job's file table must cover source + both test cases with intact
	// integrity metadata, and every referenced object must resolve through
	// the store — nothing ever lands on the local filesystem.
	job := jobs[0]
	if job.SubmissionID != created.ID.String() || len(job.Sources) != 1 || job.Sources[0].Role != SourceRoleMain {
		t.Fatalf("job linkage: %+v", job)
	}
	byKind := map[string][]File{}
	for _, file := range job.Files {
		byKind[file.Kind] = append(byKind[file.Kind], file)
	}
	if len(byKind["source"]) != 1 || len(byKind["input"]) != 2 || len(byKind["answer"]) != 2 {
		t.Fatalf("file table kinds: %+v", byKind)
	}
	sourceObject := byKind["source"][0]
	if source, err := objects.Get(context.Background(), sourceObject.ID); err != nil || source != "package main\nfunc main(){}\n" {
		t.Fatalf("source materialization broken: %q %v", source, err)
	}
	if sourceObject.SHA256 != digest("package main\nfunc main(){}\n") || sourceObject.Bytes != int64(len("package main\nfunc main(){}\n")) {
		t.Fatalf("source integrity metadata: %+v", sourceObject)
	}
	if job.Storage.Endpoint != "192.168.0.107:9000" || job.Storage.Bucket != "hsoj-files" {
		t.Fatalf("storage pointer: %+v", job.Storage)
	}

	other, _, err := identities.Register("judge-other@example.com", "password1234", "Other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.View(other.ID, created.ID); !errors.Is(err, ErrSubmissionForbidden) {
		t.Fatalf("closed submission leaked to unrelated user: %v", err)
	}
	admin, _, err := identities.Register("judge-admin@example.com", "password1234", "Admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := identities.SetRole(admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	adminView, err := service.View(admin.ID, created.ID)
	if err != nil || adminView.Source == nil {
		t.Fatalf("admin cannot inspect closed code: %#v %v", adminView, err)
	}
	events, cancel, err := service.Subscribe(ownerID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	result := JobResult{
		JobID: created.CurrentRevision.JobID.String(), RunID: created.CurrentRevision.RunID, Attempt: 1,
		Verdict: "Accepted", Score: 100, CaseCount: 2, TotalTimeMS: 12, PeakMemoryKB: 1024,
		CaseResults: []CaseResult{
			{JobID: created.CurrentRevision.JobID.String(), RunID: created.CurrentRevision.RunID, CaseID: caseIDs[0], CaseNo: 1, Verdict: "Accepted", Score: 50},
			{JobID: created.CurrentRevision.JobID.String(), RunID: created.CurrentRevision.RunID, CaseID: caseIDs[1], CaseNo: 2, Verdict: "Accepted", Score: 50},
		},
	}
	if err := service.ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	select {
	case event, ok := <-events:
		if !ok || event.Type != "submission.updated" {
			t.Fatalf("unexpected live result event: %#v ok=%v", event, ok)
		}
	default:
		t.Fatal("live result event was not delivered")
	}
	finished, err := service.View(ownerID, created.ID)
	if err != nil || finished.CurrentRevision.Status != SubmissionStatusDone ||
		finished.CurrentRevision.Verdict != "accepted" || len(finished.CurrentRevision.CaseResults) != 2 {
		t.Fatalf("result was not stored: %#v %v", finished, err)
	}

	rejudged, err := service.Rejudge(context.Background(), ownerID, created.ID, "rejudge regression", capturePublisher(&jobs))
	if err != nil || len(rejudged.Revisions) != 2 || rejudged.CurrentRevision.RevisionNo != 2 {
		t.Fatalf("rejudge revision: %#v %v", rejudged, err)
	}
	if len(jobs) != 2 || jobs[1].Attempt != 2 {
		t.Fatalf("rejudge job linkage: %+v", jobs)
	}
}

func TestSubmissionAuthorizationUsesPinnedProblemIDAfterSlugReuse(t *testing.T) {
	service, problems, identities, ownerID, _, _, _ := newJudgeFixture(t)
	viewer, _, err := identities.Register("slug-reuse-viewer@example.com", "password1234", "Viewer")
	if err != nil {
		t.Fatal(err)
	}

	original, err := problems.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "slug-reuse-original", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Original"}}, TypeCode: "traditional",
		Languages: problem.DefaultProblemLanguages(), TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := problems.RenameProblem(ownerID, original.Slug, problem.RenameProblemInput{
		Slug: "slug-reuse-renamed", ExpectedProblemID: original.ID, ConfirmLinkLoss: true, Reason: "exercise stable submission authorization",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := problems.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "slug-reuse-original", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Replacement"}}, TypeCode: "traditional",
		Languages: problem.DefaultProblemLanguages(), Grants: []problem.GrantInput{{Subject: problem.SubjectUser, SubjectID: viewer.ID, Permission: problem.PermissionView, Effect: problem.EffectAllow}},
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}

	stored := &StoredSubmission{Submission: Submission{
		ID: uuid.New(), UserID: ownerID, ProblemID: original.ID, ProblemSlug: "slug-reuse-original",
		Sharing: SubmissionSharing{IsPublic: true},
	}}
	if problems.Can(viewer.ID, stored.ProblemSlug, problem.PermissionView) != true {
		t.Fatal("fixture must grant viewer access to replacement slug")
	}
	if service.canViewSubmission(viewer.ID, stored) {
		t.Fatal("replacement problem permissions must not authorize an original submission")
	}
	if _, err := service.viewLocked(viewer.ID, stored); !errors.Is(err, ErrSubmissionForbidden) {
		t.Fatalf("viewLocked() error = %v, want ErrSubmissionForbidden", err)
	}
}

func TestOpenSourceSubmissionVisibility(t *testing.T) {
	service, _, identities, ownerID, _, _, _ := newJudgeFixture(t)
	submitter, _, err := identities.Register("open-submitter@example.com", "password1234", "Submitter")
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Create(context.Background(), SubmissionInput{
		Actor: submitter.ID, ProblemSlug: "judge-task", Language: "python/3",
		SourceText: "secret()", OpenSource: boolPointer(false),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	problemOwnerView, err := service.View(ownerID, closed.ID)
	if err != nil || problemOwnerView.Source != nil || problemOwnerView.SourceAvailable {
		t.Fatalf("problem owner unexpectedly read closed source: %#v %v", problemOwnerView, err)
	}
	created, err := service.Create(context.Background(), SubmissionInput{
		Actor: ownerID, ProblemSlug: "judge-task", Language: "python/3",
		SourceText: "print(2)", DefaultOpen: true, Public: boolPointer(true),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := identities.Register("open-viewer@example.com", "password1234", "Viewer")
	if err != nil {
		t.Fatal(err)
	}
	view, err := service.View(other.ID, created.ID)
	if err != nil || view.Source == nil || *view.Source != "print(2)" || view.CodePermission != "open" {
		t.Fatalf("open-source submission unavailable: %#v %v", view, err)
	}
}

func TestBuildJobMatchesProtocolV3(t *testing.T) {
	_, _, _, _, _, caseIDs, _ := newJudgeFixture(t)
	caseID := uuid.MustParse(caseIDs[0])
	objects := newFakeObjectStore()
	storage := StorageEndpoint{Kind: "minio", Endpoint: "192.168.0.107:9000", Bucket: "hsoj-files"}
	stored := &StoredSubmission{
		Submission: Submission{
			ID: uuid.New(), UserID: uuid.New(), ProblemID: uuid.New(),
			ProblemSlug: "judge-task", Language: "python/3",
		},
		revisions: []SubmissionRevision{{ID: uuid.New(), JobID: uuid.New(), RevisionNo: 1}},
	}
	revision := stored.currentRevision()
	job, err := buildJob(context.Background(), objects, storage, stored,
		problem.Revision{TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144},
		problem.TestDataRevision{Groups: []problem.Group{{Cases: []problem.Case{{
			ID: caseID, Type: "traditional",
			Input:          problem.Asset{Text: "1"},
			ExpectedOutput: problem.Asset{Text: "2\n"},
		}}}}},
		revision, "print(2)", "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Identity linkage: submission/problem ids; revision_no must be absent
	// from the v3 wire shape entirely.
	if job.SubmissionID != stored.ID.String() || job.Attempt != 1 {
		t.Fatalf("identity linkage: %+v", job)
	}
	if job.ProblemID != stored.ProblemID.String() {
		t.Fatalf("problem_id mismatch: %q", job.ProblemID)
	}
	// Internal python3 maps onto the worker table; KB limits become bytes.
	if job.Language != "python" {
		t.Fatalf("language mapping: %q", job.Language)
	}
	if job.Limits.MemoryBytes != 262144*1024 {
		t.Fatalf("memory unit conversion: %d", job.Limits.MemoryBytes)
	}
	// Traditional problems always carry an explicit checker kind.
	if job.Config.Checker == nil || job.Config.Checker.Kind != "default" {
		t.Fatalf("traditional checker default: %+v", job.Config.Checker)
	}
	// Every file entry resolves through the store with matching integrity.
	for _, file := range job.Files {
		object, ok := objects.Record(file.ID)
		if !ok || object.ObjectKey != file.ObjectKey || object.SHA256 != file.SHA256 || object.Bytes != file.Bytes {
			t.Fatalf("file table entry not backed by the object store: %+v", file)
		}
	}
	// The built job survives the worker's strict parser verbatim.
	payload, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	strict := json.NewDecoder(strings.NewReader(string(payload)))
	strict.DisallowUnknownFields()
	var roundTrip Job
	if err := strict.Decode(&roundTrip); err != nil {
		t.Fatalf("built job fails strict v3 parsing: %v", err)
	}
	if roundTrip.Tests[0].CaseID != caseID.String() || roundTrip.Tests[0].Input == "" || roundTrip.Tests[0].Answer == "" {
		t.Fatalf("case wiring lost: %+v", roundTrip.Tests[0])
	}
}

func TestBuildJobKeepsEmptyContestSourceAndConfiguredChecker(t *testing.T) {
	_, _, _, _, _, caseIDs, _ := newJudgeFixture(t)
	objects := newFakeObjectStore()
	storage := StorageEndpoint{Kind: "minio", Endpoint: "192.168.0.107:9000", Bucket: "hsoj-files"}
	stored := &StoredSubmission{Submission: Submission{
		ID: uuid.New(), UserID: uuid.New(), ProblemID: uuid.New(), ProblemSlug: "judge-task", Language: "python/3",
	}, revisions: []SubmissionRevision{{ID: uuid.New(), JobID: uuid.New(), RevisionNo: 1}}}
	revision := stored.currentRevision()
	problemRevision := problem.Revision{
		TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144,
		TypeConfig: map[string]any{"checker": map[string]any{
			"kind": "testlib", "source": map[string]any{"text": ""},
		}},
	}
	job, err := buildJob(context.Background(), objects, storage, stored, problemRevision,
		problem.TestDataRevision{Groups: []problem.Group{{Cases: []problem.Case{{
			ID: uuid.MustParse(caseIDs[0]), Type: "traditional",
			Input: problem.Asset{Text: ""}, ExpectedOutput: problem.Asset{Text: ""},
		}}}}}, revision, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(job.Sources) != 1 || job.Config.Checker == nil || job.Config.Checker.Kind != "testlib" || job.Config.Checker.Source == nil {
		t.Fatalf("empty source/configured checker lost: sources=%+v config=%+v", job.Sources, job.Config)
	}
	for _, id := range []string{job.Sources[0].FileID, job.Config.Checker.Source.FileID} {
		file, ok := objects.Record(id)
		if !ok || file.Bytes != 0 {
			t.Fatalf("expected explicit zero-byte object %q, got %+v (exists=%v)", id, file, ok)
		}
	}
}

// TestDualSourceCommunicationSubmission covers the communication-specific
// submission rules: partner source required for dual_source, rejected
// everywhere else, and both sources materialized.
func TestDualSourceCommunicationSubmission(t *testing.T) {
	service, problems, _, ownerID, _, _, _ := newJudgeFixture(t)
	commOwner := ownerID
	created, err := problems.CreateProblem(commOwner, problem.ProblemInput{
		Slug: "comm-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Comm task"}}, TypeCode: "communication",
		TypeConfig: map[string]any{
			"interactor":    map[string]any{"text": "#include \"testlib.h\"\nint main(){}"},
			"communication": map[string]any{"mode": "dual_source"},
		},
		Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(problems, commOwner, "comm-task", created.CurrentRevision.ID, "publish comm fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err := publishDataset(problems, commOwner, "comm-task", datasetInput{
		TypeCode: "communication", SubtaskMode: false,
		Groups: []problem.DraftGroup{{
			Name: "all", ScoringType: "sum", Score: 100,
			Cases: []problem.DraftCase{{Type: "communication"}},
		}},
		Reason: "publish comm testdata",
	}); err != nil {
		t.Fatal(err)
	}

	// Missing partner source is rejected.
	if _, err := service.Create(context.Background(), SubmissionInput{
		Actor: commOwner, ProblemSlug: "comm-task", Language: "cpp/17", SourceText: "int main(){}",
	}, nil); !errors.Is(err, ErrPartnerSourceMismatch) {
		t.Fatalf("dual_source without partner must be rejected: %v", err)
	}
	// Partner source on a traditional problem is rejected.
	if _, err := service.Create(context.Background(), SubmissionInput{
		Actor: commOwner, ProblemSlug: "judge-task", Language: "cpp/17",
		SourceText: "int main(){}", PartnerSourceText: "int main(){}",
	}, nil); !errors.Is(err, ErrPartnerSourceMismatch) {
		t.Fatalf("partner on traditional must be rejected: %v", err)
	}

	var jobs []Job
	submission, err := service.Create(context.Background(), SubmissionInput{
		Actor: commOwner, ProblemSlug: "comm-task", Language: "cpp/17",
		SourceText: "int main(){} // main", PartnerSourceText: "int main(){} // partner",
	}, capturePublisher(&jobs))
	if err != nil {
		t.Fatal(err)
	}
	_ = submission
	job := jobs[0]
	if len(job.Sources) != 2 || job.Sources[0].Role != SourceRoleMain || job.Sources[1].Role != SourceRolePartner {
		t.Fatalf("dual sources: %+v", job.Sources)
	}
	if job.Config.Communication == nil || job.Config.Communication.Mode != "dual_source" || job.Config.Interactor == nil {
		t.Fatalf("communication config: %+v", job.Config)
	}
	// Interactor materialized from inline text.
	found := false
	for _, file := range job.Files {
		if file.ID == job.Config.Interactor.FileID && file.Kind == "interactor" {
			found = true
		}
	}
	if !found {
		t.Fatalf("interactor file missing from table: %+v", job.Files)
	}
}

// TestJudgingWithoutObjectPipeline guards the fail-closed behavior: without
// an object store and storage pointer configured, submissions must not be
// accepted (jobs could never reference their files).
func TestJudgingWithoutObjectPipeline(t *testing.T) {
	identities := newTestIdentities(auth.New("access", "refresh", time.Minute, time.Hour))
	problems := problem.NewService()
	if _, _, err := identities.Register("pipeline-bootstrap@example.com", "password1234", "Bootstrap"); err != nil {
		t.Fatal(err)
	}
	owner, _, err := identities.Register("pipeline-owner@example.com", "password1234", "Owner")
	if err != nil {
		t.Fatal(err)
	}
	created, err := problems.CreateProblem(owner.ID, problem.ProblemInput{
		Slug: "pipeline-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Pipeline"}}, TypeCode: "traditional",
		Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(problems, owner.ID, "pipeline-task", created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	if _, err := publishDataset(problems, owner.ID, "pipeline-task", datasetInput{
		TypeCode: "traditional", SubtaskMode: false,
		Groups: []problem.DraftGroup{{
			Name: "all", ScoringType: "sum", Score: 100,
			Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}},
		}},
		Reason: "publish pipeline testdata",
	}); err != nil {
		t.Fatal(err)
	}
	service := NewService(problems, identities)
	// No SetObjectStore / SetStorageInfo: the pipeline is unavailable.
	if _, err := service.Create(context.Background(), SubmissionInput{
		Actor: owner.ID, ProblemSlug: "pipeline-task", Language: "cpp/17", SourceText: "int main(){}",
	}, nil); !errors.Is(err, ErrJudgeUnavailable) {
		t.Fatalf("submission without object pipeline must fail closed: %v", err)
	}
}

// TestMaterializerRejectsForeignCategoryAssets guards the last line of
// defense: fileId-reused problem assets must be testdata files of the very
// problem being judged.  Assets-category files (downloadable by any
// authenticated user) and other problems' testdata must never back judge
// config or case files.
func TestMaterializerRejectsForeignCategoryAssets(t *testing.T) {
	_, _, _, _, _, _, _ = newJudgeFixture(t)
	objects := newFakeObjectStore()
	foreign := objects.seedTestdata("other-problem", "secret checker")
	assets := StoredObject{ID: uuid.NewString(), ObjectKey: "assets/" + uuid.NewString(), SHA256: digest("x"), Bytes: 1, Category: "assets", ProblemSlug: "judge-task"}
	objects.mu.Lock()
	objects.objects[assets.ID] = assets
	objects.contents[assets.ID] = "leaky checker"
	objects.mu.Unlock()

	m := newMaterializer(objects, uuid.New(), "judge-task")
	if _, err := m.asset(context.Background(), problem.Asset{FileID: uuid.MustParse(foreign.ID)}, "checker", "text/x-c++src"); err == nil {
		t.Fatal("another problem's testdata must be rejected")
	}
	if _, err := m.asset(context.Background(), problem.Asset{FileID: uuid.MustParse(assets.ID)}, "checker", "text/x-c++src"); err == nil {
		t.Fatal("assets-category file must be rejected")
	}
	own := objects.seedTestdata("judge-task", "own checker")
	if _, err := m.asset(context.Background(), problem.Asset{FileID: uuid.MustParse(own.ID)}, "checker", "text/x-c++src"); err != nil {
		t.Fatalf("own testdata asset must be accepted: %v", err)
	}
}

func TestSubmissionRecordsCodeBytes(t *testing.T) {
	service, _, identities, ownerID, _, _, _ := newJudgeFixture(t)
	outsider, _, err := identities.Register("codebytes-viewer@example.com", "password1234", "Viewer")
	if err != nil {
		t.Fatal(err)
	}
	code := "#include <iostream>\nint main() { return 0; }\n"
	created, err := service.Create(context.Background(), SubmissionInput{
		Actor: ownerID, ProblemSlug: "judge-task", Language: "cpp/17", SourceText: code,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if created.CodeBytes != int64(len(code)) {
		t.Fatalf("expected codeBytes=%d, got %d", len(code), created.CodeBytes)
	}
	// Hidden-source viewer must still receive codeBytes even when Source is withheld.
	public := true
	open := false
	privateSub, err := service.Create(context.Background(), SubmissionInput{
		Actor: ownerID, ProblemSlug: "judge-task", Language: "cpp/17", SourceText: code, Public: &public, OpenSource: &open,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	view, err := service.View(outsider.ID, privateSub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Source != nil || view.CodeBytes != int64(len(code)) {
		t.Fatalf("expected withheld source with codeBytes=%d, got source=%v codeBytes=%d", len(code), view.Source, view.CodeBytes)
	}
}

func TestRunSampleExpectedOutputAndExecutionOnly(t *testing.T) {
	service, _, _, ownerID, _, _, objects := newJudgeFixture(t)
	for _, test := range []struct {
		name     string
		answer   *string
		runOnly  bool
		wantSize int64
	}{
		{name: "omitted", runOnly: true},
		{name: "empty", answer: stringPointer(""), wantSize: 0},
		{name: "nonempty", answer: stringPointer("expected\n"), wantSize: int64(len("expected\n"))},
	} {
		t.Run(test.name, func(t *testing.T) {
			var jobs []Job
			_, _, err := service.RunSample(context.Background(), SampleRunRequest{
				Actor: ownerID, ProblemSlug: "judge-task", Language: "python/3",
				Source: "print(1)", SampleInput: "input", ExpectedOutput: test.answer,
			}, capturePublisher(&jobs))
			if err != nil {
				t.Fatal(err)
			}
			if len(jobs) != 1 || jobs[0].RunOnly != test.runOnly {
				t.Fatalf("jobs=%+v", jobs)
			}
			job := jobs[0]
			if job.ProblemType != "traditional" || len(job.Tests) != 1 {
				t.Fatalf("unexpected job: %+v", job)
			}
			if test.answer == nil {
				if job.Tests[0].Answer != "" || job.Config.Checker != nil {
					t.Fatalf("execution-only job includes answer/checker: %+v", job)
				}
				return
			}
			if job.Tests[0].Answer == "" {
				t.Fatal("expected answer reference")
			}
			object, ok := objects.Record(job.Tests[0].Answer)
			if !ok || object.OwnerID != ownerID || object.Bytes != test.wantSize {
				t.Fatalf("answer object = %+v, exists=%v", object, ok)
			}
			if job.Config.Checker == nil {
				t.Fatal("answer-backed IDE run must use checker")
			}
		})
	}
}

func stringPointer(value string) *string { return &value }

func TestPersistSourcePreservesArbitraryBytes(t *testing.T) {
	raw := string([]byte{'a', 0, 0xff, 'b'})
	display, encoded := persistSource(raw)
	if encoded == "" || !utf8.ValidString(display) || strings.ContainsRune(display, '\x00') {
		t.Fatalf("source not made safe for PostgreSQL: display=%q encoded=%q", display, encoded)
	}
	restored, err := restorePersistedSource(display, encoded)
	if err != nil || restored != raw {
		t.Fatalf("restorePersistedSource() = %q, %v; want exact bytes %q", restored, err, raw)
	}
	display, encoded = persistSource("ordinary source\n")
	if display != "ordinary source\n" || encoded != "" {
		t.Fatalf("ordinary source changed during persistence: %q, %q", display, encoded)
	}
}

func TestBatchChildViewExposesBatchContestantAndKeepsOwner(t *testing.T) {
	service, _, _, ownerID, problemID, _, _ := newJudgeFixture(t)
	bootstrapAdmin, _, err := service.identities.(*testIdentities).Service.Login("judge-bootstrap@example.com", "password1234")
	if err != nil {
		t.Fatal(err)
	}
	subID := uuid.New()
	revID := uuid.New()
	now := time.Now().UTC()
	service.mu.Lock()
	service.items[subID] = &StoredSubmission{
		Submission: Submission{
			ID: subID, UserID: ownerID, ProblemID: problemID, ProblemSlug: "judge-task",
			Language: "cpp/17", BatchID: uuid.New(), BatchContestant: "BJ-01",
			CurrentRevisionID: revID, CreatedAt: now, UpdatedAt: now,
		},
		revisions: []SubmissionRevision{{ID: revID, RevisionNo: 1, Status: SubmissionStatusDone, Verdict: "accepted", VerdictCode: "accepted", CreatedAt: now}},
	}
	service.mu.Unlock()
	if _, err := service.View(ownerID, subID); !errors.Is(err, ErrSubmissionForbidden) {
		t.Fatalf("non-admin View() error = %v, want ErrSubmissionForbidden", err)
	}
	view, err := service.View(bootstrapAdmin.ID, subID)
	if err != nil {
		t.Fatal(err)
	}
	if view.BatchContestant != "BJ-01" || view.UserID != ownerID {
		t.Fatalf("batch child View() = %+v, want BatchContestant=%q and UserID=%s", view, "BJ-01", ownerID)
	}
}

type contestBatchPolicyFixture struct {
	contestID uuid.UUID
	managerID uuid.UUID
	ownerID   uuid.UUID
}

func (*contestBatchPolicyFixture) ContestPubliclyVisible(uuid.UUID) bool { return false }
func (p *contestBatchPolicyFixture) CanReadContestBatch(actor, contestID, batchOwnerID uuid.UUID, _ time.Time) bool {
	if contestID != p.contestID {
		return false
	}
	return actor == p.managerID || actor == batchOwnerID && batchOwnerID == p.ownerID
}

func TestBatchChildViewRespectsContestBatchPolicyAndTestdataPermission(t *testing.T) {
	service, problems, identities, ownerID, _, _, _ := newJudgeFixture(t)
	probDetail, err := problems.Problem(ownerID, "judge-task")
	if err != nil {
		t.Fatal(err)
	}
	problemID := probDetail.ID
	manager, _, err := identities.Register("batch-manager@example.com", "password1234", "Manager")
	if err != nil {
		t.Fatal(err)
	}
	batchOwner, _, err := identities.Register("batch-owner@example.com", "password1234", "BatchOwner")
	if err != nil {
		t.Fatal(err)
	}
	outsider, _, err := identities.Register("batch-outsider@example.com", "password1234", "Outsider")
	if err != nil {
		t.Fatal(err)
	}
	// Grant View (without Edit) so batchOwner can view the problem statement,
	// while problem testdata download remains disabled unless permitted.
	_ = problems
	contestID := uuid.New()
	service.SetContestVisibilitySource(&contestBatchPolicyFixture{
		contestID: contestID, managerID: manager.ID, ownerID: batchOwner.ID,
	})
	subID := uuid.New()
	revID := uuid.New()
	now := time.Now().UTC()
	service.mu.Lock()
	service.items[subID] = &StoredSubmission{
		Submission: Submission{
			ID: subID, UserID: batchOwner.ID, ProblemID: problemID, ProblemSlug: "judge-task",
			Language: "cpp/17", BatchID: uuid.New(), BatchContestant: "Alice",
			CurrentRevisionID: revID, CreatedAt: now, UpdatedAt: now,
		},
		batchContestID: contestID,
		batchOwnerID:   batchOwner.ID,
		source:         "int main(){return 0;}",
		revisions: []SubmissionRevision{{
			ID: revID, RevisionNo: 1, Status: SubmissionStatusDone, Verdict: "runtime_error", VerdictCode: "runtime_error",
			Message: "SECRET-RE-MSG", CreatedAt: now,
			CaseResults: []CaseRecord{{
				CaseID: uuid.NewString(), CaseNo: 1, Verdict: "runtime_error", VerdictCode: "runtime_error",
				Message:   "SECRET-CASE-MSG",
				Artifacts: &Artifacts{Output: &Artifact{Preview: "SECRET-OUT", Bytes: 10}, CheckerOutput: &Artifact{Preview: "OK", Bytes: 2}},
			}},
		}},
	}
	service.mu.Unlock()

	if _, err := service.View(outsider.ID, subID); !errors.Is(err, ErrSubmissionForbidden) {
		t.Fatalf("outsider View() error = %v, want ErrSubmissionForbidden", err)
	}
	// Batch owner without testdata permission sees source + checker output,
	// while protected output and runtime_error messages are stripped.
	ownerView, err := service.View(batchOwner.ID, subID)
	if err != nil {
		t.Fatal(err)
	}
	if !ownerView.SourceAvailable || ownerView.Source == nil || *ownerView.Source != "int main(){return 0;}" {
		t.Fatalf("batch owner lost source visibility: %+v", ownerView)
	}
	if ownerView.CurrentRevision.Message != "" || ownerView.CurrentRevision.CaseResults[0].Message != "" || ownerView.CurrentRevision.CaseResults[0].Artifacts.Output != nil {
		t.Fatalf("protected testdata output leaked to non-privileged batch viewer: %+v", ownerView.CurrentRevision)
	}
	if ownerView.CurrentRevision.CaseResults[0].Artifacts.CheckerOutput == nil {
		t.Fatal("checkerOutput should remain visible")
	}
	// Problem author (ownerID added as contest manager here) has testdata access and sees full output.
	service.SetContestVisibilitySource(&contestBatchPolicyFixture{
		contestID: contestID, managerID: ownerID, ownerID: batchOwner.ID,
	})
	authorView, err := service.View(ownerID, subID)
	if err != nil {
		t.Fatal(err)
	}
	if authorView.CurrentRevision.Message != "SECRET-RE-MSG" || authorView.CurrentRevision.CaseResults[0].Artifacts.Output == nil {
		t.Fatalf("problem editor did not retain protected testdata output: %+v", authorView.CurrentRevision)
	}
}

func TestOrderContestBatchSourcesGroupsByProblemForWorkerMicroCache(t *testing.T) {
	input := []ContestBatchSource{
		{Contestant: "Bob", Label: "Apple"},
		{Contestant: "Alice", Label: "Apple"},
		{Contestant: "Bob", Label: "tree"},
		{Contestant: "Alice", Label: "TREE"},
	}
	got := orderContestBatchSources(input, []string{"tree", "Apple"})
	type pair struct{ contestant, label string }
	want := []pair{
		{"Alice", "TREE"},
		{"Bob", "tree"},
		{"Alice", "Apple"},
		{"Bob", "Apple"},
	}
	if len(got) != len(want) {
		t.Fatalf("ordered len=%d want=%d", len(got), len(want))
	}
	for i := range want {
		if got[i].Contestant != want[i].contestant || got[i].Label != want[i].label {
			t.Fatalf("index %d = (%s,%s), want (%s,%s)", i, got[i].Contestant, got[i].Label, want[i].contestant, want[i].label)
		}
	}
}

func TestRenameContestBatchValidation(t *testing.T) {
	got, err := normalizeContestBatchName("  测试批次 Day 1  ")
	if err != nil || got != "测试批次 Day 1" {
		t.Fatalf("normalize valid got (%q, %v)", got, err)
	}
	if empty, err := normalizeContestBatchName("   "); err != nil || empty != "" {
		t.Fatalf("normalize blank got (%q, %v)", empty, err)
	}
	if _, err := normalizeContestBatchName(strings.Repeat("测", 120)); err != nil {
		t.Fatalf("120 CJK runes unexpectedly rejected: %v", err)
	}
	if _, err := normalizeContestBatchName(strings.Repeat("测", 121)); err != ErrInvalidSubmission {
		t.Fatalf("121 CJK runes got %v, want ErrInvalidSubmission", err)
	}
	if _, err := normalizeContestBatchName("bad\nname"); err != ErrInvalidSubmission {
		t.Fatalf("control char got %v, want ErrInvalidSubmission", err)
	}
	ctx := context.Background()
	s := NewService(nil, nil)
	if _, err := s.RenameContestBatch(ctx, uuid.New(), uuid.New(), uuid.New(), "Batch", false); err != ErrInvalidSubmission {
		t.Fatalf("nil db got %v, want ErrInvalidSubmission", err)
	}
	if _, err := s.RenameContestBatch(ctx, uuid.Nil, uuid.New(), uuid.New(), "Batch", false); err != ErrInvalidSubmission {
		t.Fatalf("nil actor got %v, want ErrInvalidSubmission", err)
	}
}
