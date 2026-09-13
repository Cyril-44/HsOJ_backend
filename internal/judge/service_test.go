package judge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/problem"
)

func boolPointer(value bool) *bool { return &value }

func newJudgeFixture(t *testing.T) (*Service, *auth.Service, uuid.UUID, uuid.UUID, []string) {
	t.Helper()
	identities := auth.New("access", "refresh", time.Minute, time.Hour)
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
		Slug: "judge-task", Locale: "en-US", Title: "Judge task", TypeCode: "traditional",
		Visibility: problem.VisibilityPublic, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	published, err := problems.PublishRevision(owner.ID, "judge-task", created.CurrentRevision.ID, "publish judge fixture")
	if err != nil {
		t.Fatal(err)
	}
	testdata, err := problems.CreateTestData(owner.ID, "judge-task", problem.TestDataInput{
		ProblemRevisionID: &published.CurrentRevision.ID,
		Groups: []problem.GroupInput{{
			Name: "samples",
			Cases: []problem.CaseInput{
				{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}},
				{Type: "traditional", Input: problem.Asset{Text: "3"}, ExpectedOutput: problem.Asset{Text: "4"}},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishedTestdata, err := problems.PublishTestData(owner.ID, "judge-task", testdata.ID.String(), "publish judge testdata")
	if err != nil {
		t.Fatal(err)
	}
	caseIDs := make([]string, 0, 2)
	for _, group := range publishedTestdata.Groups {
		for _, testCase := range group.Cases {
			caseIDs = append(caseIDs, testCase.ID.String())
		}
	}
	return NewService(problems, identities), identities, owner.ID, published.CurrentRevision.ID, caseIDs
}

func TestSubmissionTemporaryTransferHistoryAndCodePermissions(t *testing.T) {
	service, identities, ownerID, _, caseIDs := newJudgeFixture(t)
	teamID := uuid.New()
	if err := identities.AddTeamMember(teamID, ownerID); err != nil {
		t.Fatal(err)
	}
	created, err := service.Create(context.Background(), SubmissionInput{
		Actor: ownerID, TeamID: teamID, ProblemSlug: "judge-task", Language: "go",
		SourceText: "package main\nfunc main(){}\n", OpenSource: boolPointer(false),
		IdempotencyKey: "create-once",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join("/tmp/problem", created.ID.String()))
	if created.Source == nil || *created.Source != "package main\nfunc main(){}\n" || created.CodePermission != "owner" {
		t.Fatalf("subject cannot access internal code: %#v", created)
	}
	peer, _, err := identities.Register("judge-peer@example.com", "password1234", "Peer")
	if err != nil {
		t.Fatal(err)
	}
	if err := identities.AddTeamMember(teamID, peer.ID); err != nil {
		t.Fatal(err)
	}
	peerView, err := service.View(peer.ID, created.ID)
	if err != nil || peerView.Source == nil || peerView.CodePermission != "team" {
		t.Fatalf("team member cannot access internal code: %#v %v", peerView, err)
	}
	if len(created.Revisions) != 1 || created.Revisions[0].CaseResults != nil {
		t.Fatalf("unexpected initial revision: %#v", created.Revisions)
	}
	replayed, err := service.Create(context.Background(), SubmissionInput{
		Actor: ownerID, TeamID: teamID, ProblemSlug: "judge-task", Language: "go",
		SourceText: "package main\nfunc main(){}\n", OpenSource: boolPointer(false),
		IdempotencyKey: "create-once",
	}, nil)
	if err != nil || replayed.ID != created.ID || replayed.CurrentRevision.JobID != created.CurrentRevision.JobID {
		t.Fatalf("idempotency replay: %#v %v", replayed, err)
	}
	root := filepath.Join("/tmp/problem", created.ID.String(), "1")
	source, err := os.ReadFile(filepath.Join(root, "source.txt"))
	if err != nil || string(source) != "package main\nfunc main(){}\n" {
		t.Fatalf("temporary source transfer failed: %q %v", source, err)
	}
	if _, err := os.Stat(filepath.Join(root, "cases")); err != nil {
		t.Fatalf("temporary testdata transfer failed: %v", err)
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
			{JobID: created.CurrentRevision.JobID.String(), RunID: created.CurrentRevision.RunID, CaseID: caseIDs[0], CaseNo: 1, Status: "done", Verdict: "Accepted", Score: 50},
			{JobID: created.CurrentRevision.JobID.String(), RunID: created.CurrentRevision.RunID, CaseID: caseIDs[1], CaseNo: 2, Status: "done", Verdict: "Accepted", Score: 50},
		},
	}
	if err := service.ApplyResult(result); err != nil {
		t.Fatal(err)
	}
	select {
	case event, ok := <-events:
		if !ok || event.Type != "submission.updated" || event.Data.CurrentRevision.Verdict != "accepted" {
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

	rejudged, err := service.Rejudge(context.Background(), ownerID, created.ID, "rejudge regression", nil)
	if err != nil || len(rejudged.Revisions) != 2 || rejudged.CurrentRevision.RevisionNo != 2 {
		t.Fatalf("rejudge revision: %#v %v", rejudged, err)
	}
	if _, err := os.Stat(filepath.Join("/tmp/problem", created.ID.String(), "2", "source.txt")); err != nil {
		t.Fatalf("rejudge transfer failed: %v", err)
	}
}

func TestOpenSourceSubmissionVisibility(t *testing.T) {
	service, identities, ownerID, _, _ := newJudgeFixture(t)
	submitter, _, err := identities.Register("open-submitter@example.com", "password1234", "Submitter")
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Create(context.Background(), SubmissionInput{
		Actor: submitter.ID, ProblemSlug: "judge-task", Language: "python3",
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
		Actor: ownerID, ProblemSlug: "judge-task", Language: "python3",
		SourceText: "print(2)", DefaultOpen: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join("/tmp/problem", created.ID.String()))
	other, _, err := identities.Register("open-viewer@example.com", "password1234", "Viewer")
	if err != nil {
		t.Fatal(err)
	}
	view, err := service.View(other.ID, created.ID)
	if err != nil || view.Source == nil || *view.Source != "print(2)" || view.CodePermission != "open" {
		t.Fatalf("open-source submission unavailable: %#v %v", view, err)
	}
}

func TestTempTransferSecurityAndChecksum(t *testing.T) {
	submissionID := "67b67d18-0000-4000-8000-000000000001"
	root := filepath.Join("/tmp/problem", submissionID, "1")
	if err := os.MkdirAll(filepath.Join(root, "source"), 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	content := "source"
	sum := sha256.Sum256([]byte(content))
	if err := os.WriteFile(filepath.Join(root, "source", "main"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	job := Job{SubmissionID: submissionID, RevisionNo: 1, Transfer: &TransferConfig{Kind: "temp_directory", RootPath: root}}
	ref := AssetRef{
		TransferKind: "temp_file", Path: "source/main",
		SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(content)),
	}
	path, err := job.ResolveTempObject(ref)
	if err != nil || path != filepath.Join(root, "source", "main") {
		t.Fatalf("safe temp path rejected: %q %v", path, err)
	}
	escape := ref
	escape.Path = "../escape"
	if err := escape.Validate("object"); err == nil {
		t.Fatal("escaping temporary path accepted")
	}
	// The worker strongly validates root_path against submission/revision.
	if err := (TransferConfig{Kind: "temp_directory", RootPath: "/tmp/outside"}).Validate(submissionID, 1); err == nil {
		t.Fatal("outside temporary root accepted")
	}
	if err := (TransferConfig{Kind: "temp_directory", RootPath: "/tmp/problem/" + submissionID + "/2"}).Validate(submissionID, 1); err == nil {
		t.Fatal("root_path revision mismatch accepted")
	}
}

func TestBuildTempJobMatchesProtocolV2(t *testing.T) {
	_, _, _, _, caseIDs := newJudgeFixture(t)
	stored := &StoredSubmission{
		Submission: Submission{ID: uuid.New(), ProblemID: uuid.New(), Language: "python3"},
		revisions:  []SubmissionRevision{{ID: uuid.New(), JobID: uuid.New(), RevisionNo: 1}},
	}
	defer os.RemoveAll(filepath.Join(TempRootPrefix, stored.ID.String()))
	revision := stored.currentRevision()
	job, _, err := buildTempJob(stored,
		problem.Revision{TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144},
		problem.TestDataRevision{Groups: []problem.Group{{Cases: []problem.Case{{
			ID: uuid.MustParse(caseIDs[0]), Type: "traditional",
			Input:          problem.Asset{Text: "1"},
			ExpectedOutput: problem.Asset{Text: "2\n"},
		}}}}},
		revision, "print(2)")
	if err != nil {
		t.Fatal(err)
	}

	// Identity linkage: submission/revision/problem ids + root_path mirror.
	if job.SubmissionID != stored.ID.String() || job.RevisionNo != 1 || job.Attempt != 1 {
		t.Fatalf("identity linkage: %+v", job)
	}
	if job.ProblemID != stored.ProblemID.String() {
		t.Fatalf("problem_id mismatch: %q", job.ProblemID)
	}
	if job.Transfer == nil || job.Transfer.RootPath != TempRootPrefix+"/"+job.SubmissionID+"/1" {
		t.Fatalf("root_path must mirror submission/revision: %+v", job.Transfer)
	}
	// Internal python3 maps onto the worker table; KB limits become bytes.
	if job.Language != "python" {
		t.Fatalf("language mapping: %q", job.Language)
	}
	if job.Limits.MemoryBytes != 262144*1024 {
		t.Fatalf("memory unit conversion: %d", job.Limits.MemoryBytes)
	}
	// Uniform token checker + v2 field names survive strict parsing.
	payload, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	strict := json.NewDecoder(strings.NewReader(string(payload)))
	strict.DisallowUnknownFields()
	var roundTrip Job
	if err := strict.Decode(&roundTrip); err != nil {
		t.Fatalf("built job fails strict v2 parsing: %v", err)
	}
	if roundTrip.Tests[0].Checker == nil || roundTrip.Tests[0].Checker.Kind != "token" {
		t.Fatal("expected uniform token checker on scored cases")
	}
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	if _, exists := raw["source"].(map[string]any)["uuid"]; exists {
		t.Fatal("v2 source must not carry uuid")
	}
	if roundTrip.Tests[0].CaseID == "" {
		t.Fatal("v2 case_id missing")
	}
}
