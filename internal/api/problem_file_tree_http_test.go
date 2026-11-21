package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func TestProblemUploadHistoryChangesStayWithinGroupedOperation(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "interleaved-upload-history@files.local")
	slug := mustCreateProblem(t, s, owner, "interleaved-upload-history", uuid.Nil, false, false)
	groupedOperation := uuid.New()
	commit := func(operation uuid.UUID, name, content string) {
		t.Helper()
		file, err := s.storageService.PrepareProblemFile(context.Background(), owner, slug, name, content, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.storageService.CommitProblemFiles(context.Background(), owner, slug, operation, "upload", "interleaved history fixture", []storage.FileRecord{*file}, nil); err != nil {
			t.Fatal(err)
		}
	}
	commit(groupedOperation, "a-one.in", "a1")
	commit(uuid.New(), "middle.in", "b")
	commit(groupedOperation, "a-two.in", "a2")

	revisions, err := s.problemService.Revisions(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	var grouped []problem.Revision
	for _, revision := range revisions {
		if revision.OperationID == groupedOperation {
			grouped = append(grouped, revision)
		}
	}
	if len(grouped) != 2 {
		t.Fatalf("expected two immutable chunks in one operation, got %d", len(grouped))
	}
	firstRevisionNo := grouped[0].RevisionNo
	for _, part := range grouped[1:] {
		if part.RevisionNo < firstRevisionNo {
			firstRevisionNo = part.RevisionNo
		}
	}
	for _, revision := range grouped {
		sectionID := testdataSectionRevisionID(t, s, owner, slug, revision.ID)
		response := doJSON(t, s, http.MethodGet, "/problems/"+slug+"/history/testdata/"+sectionID.String()+"/files", token, "")
		if response.Code != http.StatusOK {
			t.Fatalf("history files: %d %s", response.Code, response.Body.String())
		}
		var result struct {
			Data struct {
				Items   []storage.FileRecord        `json:"items"`
				Changes []storage.ProblemFileChange `json:"changes"`
			} `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		want := []string{"a-one.in"}
		wantItems := 1
		if revision.RevisionNo > firstRevisionNo {
			want = []string{"a-one.in", "a-two.in"}
			wantItems = 3
		}
		if len(result.Data.Items) != wantItems {
			t.Fatalf("manifest snapshot size for revision %d: got %d want %d", revision.RevisionNo, len(result.Data.Items), wantItems)
		}
		got := make([]string, 0, len(result.Data.Changes))
		for _, change := range result.Data.Changes {
			if change.After != nil {
				got = append(got, change.After.Path)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("operation changes at revision %d: got %v want %v", revision.RevisionNo, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("operation changes at revision %d: got %v want %v", revision.RevisionNo, got, want)
			}
		}
	}
}

func problemTreeHTTPWrite(
	t *testing.T,
	s *Server,
	method, route, token string,
	version int,
	body any,
) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, route, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("If-Match", `"`+strconv.Itoa(version)+`"`)
	r.Header.Set("X-Recaptcha-Token", "problem_write")
	r.Header.Set("Idempotency-Key", uuid.NewString())
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	return w
}

func commitProblemTreeFixture(
	t *testing.T,
	s *Server,
	owner uuid.UUID,
	slug, name, content string,
) storage.FileRecord {
	t.Helper()
	file, err := s.storageService.PrepareProblemFile(context.Background(), owner, slug, name, content, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.storageService.CommitProblemFiles(context.Background(), owner, slug, uuid.New(), "upload", "tree HTTP fixture", []storage.FileRecord{*file}, nil); err != nil {
		t.Fatal(err)
	}
	return *file
}

func treeHTTPErrorCode(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Error.Code
}

func TestProblemFileTreeHTTPOperationsAndSelectedRestore(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "problem-tree-http-owner@files.local")
	slug := mustCreateProblem(t, s, owner, "problem-tree-http", uuid.Nil, false, false)
	input := commitProblemTreeFixture(t, s, owner, slug, "cases/input.in", "input bytes")
	answer := commitProblemTreeFixture(t, s, owner, slug, "cases/sub/answer.out", "answer bytes")
	commitProblemTreeFixture(t, s, owner, slug, "cases/sub/.keep", "")
	initial, err := s.problemService.SystemProblem(slug)
	if err != nil {
		t.Fatal(err)
	}

	currentVersion := func() int {
		t.Helper()
		snapshot, err := s.problemService.Editor(owner, slug)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot.SectionVersions.Testdata
	}
	postOperation := func(operation storage.TreeOperation, version int) *httptest.ResponseRecorder {
		t.Helper()
		return problemTreeHTTPWrite(t, s, http.MethodPost,
			"/problems/"+slug+"/files/operations", token, version,
			map[string]any{"action": operation.Action, "entryIds": operation.EntryIDs,
				"destinationPath": operation.DestinationPath, "name": operation.Name,
				"replace": operation.Replace, "reason": "tree HTTP regression"})
	}

	w := postOperation(storage.TreeOperation{Action: "mkdir", Name: "copies"}, currentVersion())
	if w.Code != http.StatusOK {
		t.Fatalf("mkdir: %d %s", w.Code, w.Body.String())
	}
	if got, want := w.Header().Get("X-HsOJ-Revision"), strconv.Itoa(currentVersion()); got != want {
		t.Fatalf("revision receipt=%q want=%q", got, want)
	}

	w = postOperation(storage.TreeOperation{
		Action: "copy", EntryIDs: []string{"dir:cases"}, DestinationPath: "copies",
	}, currentVersion())
	if w.Code != http.StatusOK {
		t.Fatalf("recursive folder copy: %d %s", w.Code, w.Body.String())
	}
	manifest := map[string]storage.FileRecord{}
	for _, file := range s.storageService.ProblemFiles(slug) {
		manifest[file.Path] = file
	}
	for _, test := range []struct {
		original storage.FileRecord
		copied   storage.FileRecord
		content  string
	}{
		{input, manifest["copies/cases/input.in"], "input bytes"},
		{answer, manifest["copies/cases/sub/answer.out"], "answer bytes"},
	} {
		if test.copied.ID == "" || test.copied.ID == test.original.ID || test.copied.OwnerID != owner {
			t.Fatalf("copy did not get a fresh actor-owned registry UUID: %+v", test.copied)
		}
		if raw, err := s.storageService.Get(context.Background(), test.copied.ID); err != nil || raw != test.content {
			t.Fatalf("copy bytes differ: %q, %v", raw, err)
		}
	}
	if manifest["copies/cases/sub/.keep"].ID == "" || manifest["copies/cases/sub/.keep"].ID == manifest["cases/sub/.keep"].ID {
		t.Fatal("recursive copy reused an empty-folder marker")
	}

	beforeConflict := append([]storage.FileRecord{}, s.storageService.ProblemFiles(slug)...)
	historyBeforeConflict, err := s.problemService.History(owner, slug, "files", 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	w = postOperation(storage.TreeOperation{
		Action: "copy", EntryIDs: []string{"dir:cases"}, DestinationPath: "copies",
	}, currentVersion())
	if w.Code != http.StatusConflict || treeHTTPErrorCode(t, w) != "path_exists" {
		t.Fatalf("collision should be replaceable only by explicit path_exists: %d %s", w.Code, w.Body.String())
	}
	if got := s.storageService.ProblemFiles(slug); len(got) != len(beforeConflict) {
		t.Fatal("failed recursive collision changed the manifest")
	}
	historyAfterConflict, err := s.problemService.History(owner, slug, "files", 1, 100)
	if err != nil || historyAfterConflict.Total != historyBeforeConflict.Total {
		t.Fatalf("failed collision appended history: before=%d after=%d err=%v", historyBeforeConflict.Total, historyAfterConflict.Total, err)
	}
	w = postOperation(storage.TreeOperation{
		Action: "move", EntryIDs: []string{"dir:cases"}, DestinationPath: "cases/sub",
	}, currentVersion())
	if w.Code != http.StatusConflict || treeHTTPErrorCode(t, w) != "invalid_destination" {
		t.Fatalf("descendant move must be invalid_destination: %d %s", w.Code, w.Body.String())
	}
	w = postOperation(storage.TreeOperation{
		Action: "delete", EntryIDs: []string{input.ID, uuid.NewString()},
	}, currentVersion())
	if w.Code != http.StatusNotFound {
		t.Fatalf("mixed valid/missing selection should fail atomically: %d %s", w.Code, w.Body.String())
	}
	if got := s.storageService.ProblemFiles(slug); len(got) != len(beforeConflict) {
		t.Fatal("partial invalid selection changed the manifest")
	}

	w = postOperation(storage.TreeOperation{Action: "delete", EntryIDs: []string{input.ID}}, currentVersion())
	if w.Code != http.StatusOK {
		t.Fatalf("delete before selected restore: %d %s", w.Code, w.Body.String())
	}
	deletedHistory, err := s.problemService.History(owner, slug, "files", 1, 100)
	if err != nil || len(deletedHistory.Items) == 0 || deletedHistory.Items[0].Action != "files_delete" {
		t.Fatalf("delete revision unavailable: %+v %v", deletedHistory, err)
	}
	deleteRevision := deletedHistory.Items[0].ID
	deleteSectionID := testdataSectionRevisionID(t, s, owner, slug, deleteRevision)
	w = problemTreeHTTPWrite(t, s, http.MethodPost,
		"/problems/"+slug+"/history/testdata/"+deleteSectionID.String()+"/files/restore", token, currentVersion(),
		map[string]any{"paths": []string{"cases/input.in"}, "source": "before", "reason": "restore selected fixture"})
	if w.Code != http.StatusOK {
		t.Fatalf("selected historical file restore: %d %s", w.Code, w.Body.String())
	}
	manifest = map[string]storage.FileRecord{}
	for _, file := range s.storageService.ProblemFiles(slug) {
		manifest[file.Path] = file
	}
	if manifest["cases/input.in"].ID != input.ID || manifest["copies/cases/input.in"].ID == "" {
		t.Fatal("selected restore failed or removed an unrelated copied file")
	}
	final, err := s.problemService.SystemProblem(slug)
	if err != nil {
		t.Fatal(err)
	}
	if final.PublishedRevisionID != initial.PublishedRevisionID ||
		final.CurrentRevision.TestdataID != initial.CurrentRevision.TestdataID {
		t.Fatal("file tree operation changed published head or testcase module")
	}
	if receipt, want := w.Header().Get("X-HsOJ-Revision"), strconv.Itoa(currentVersion()); receipt != want {
		t.Fatalf("selected restore did not append an editor revision receipt: %q", receipt)
	}

	// A history revision from another slug must never restore into this space.
	other := mustCreateProblem(t, s, owner, "problem-tree-foreign", uuid.Nil, false, false)
	commitProblemTreeFixture(t, s, owner, other, "foreign.in", "foreign")
	foreignHistory, err := s.problemService.History(owner, other, "files", 1, 10)
	if err != nil || len(foreignHistory.Items) == 0 {
		t.Fatalf("foreign fixture history missing: %+v %v", foreignHistory, err)
	}
	beforeForeignAttempt := len(s.storageService.ProblemFiles(slug))
	foreignSectionID := testdataSectionRevisionID(t, s, owner, other, foreignHistory.Items[0].ID)
	w = problemTreeHTTPWrite(t, s, http.MethodPost,
		"/problems/"+slug+"/history/testdata/"+foreignSectionID.String()+"/files/restore", token, currentVersion(),
		map[string]any{"paths": []string{"foreign.in"}, "source": "before"})
	if w.Code != http.StatusNotFound || len(s.storageService.ProblemFiles(slug)) != beforeForeignAttempt {
		t.Fatalf("foreign history revision crossed problem boundary: %d %s", w.Code, w.Body.String())
	}

	viewer, viewerToken := fixUser(t, s, "problem-tree-http-viewer@files.local")
	if _, err := s.problemService.BatchGrants(owner, slug, problem.BatchGrantInput{
		Subjects:    []problem.GrantSubject{{Kind: problem.SubjectUser, ID: viewer}},
		Permissions: []problem.Permission{problem.PermissionView}, Effect: "allow", Reason: "tree viewer fixture",
	}); err != nil {
		t.Fatal(err)
	}
	w = problemTreeHTTPWrite(t, s, http.MethodPost,
		"/problems/"+slug+"/files/operations", viewerToken, currentVersion(),
		map[string]any{"action": "mkdir", "name": "forbidden"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("viewer changed tree: %d %s", w.Code, w.Body.String())
	}

	// A stale If-Match must reject without changing either manifest or history.
	version := currentVersion()
	if version <= 1 {
		t.Fatalf("unexpected editor version after file operations: %d", version)
	}
	beforeStale := len(s.storageService.ProblemFiles(slug))
	w = problemTreeHTTPWrite(t, s, http.MethodPost,
		"/problems/"+slug+"/files/operations", token, version-1,
		map[string]any{"action": "mkdir", "name": "stale"})
	if w.Code != http.StatusConflict || treeHTTPErrorCode(t, w) != "revision_conflict" ||
		len(s.storageService.ProblemFiles(slug)) != beforeStale {
		t.Fatalf("stale editor revision was not atomic: %d %s", w.Code, w.Body.String())
	}
}

func TestProblemFileTreeHTTPRejectsInvalidHistoryKinds(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "problem-tree-invalid-history@files.local")
	slug := mustCreateProblem(t, s, owner, "problem-tree-invalid-history", uuid.Nil, false, false)
	input := commitProblemTreeFixture(t, s, owner, slug, "input.in", "bytes")
	if err := s.storageService.DeleteProblemFiles(context.Background(), owner, slug, []string{input.ID}, "delete fixture", nil); err != nil {
		t.Fatal(err)
	}
	// The initial testdata section belongs to this slug but is not a file
	// operation and must not be accepted as a selected-file restore source.
	version, err := s.problemService.Editor(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	sectionHistory, err := s.problemService.SectionHistory(owner, slug, "testdata", 1, 20)
	if err != nil || len(sectionHistory.Items) == 0 {
		t.Fatal("testdata history unavailable", err)
	}
	initialSectionID := sectionHistory.Items[len(sectionHistory.Items)-1].ID
	w := problemTreeHTTPWrite(t, s, http.MethodPost,
		"/problems/"+slug+"/history/testdata/"+initialSectionID.String()+"/files/restore", token, version.SectionVersions.Testdata,
		map[string]any{"paths": []string{"input.in"}, "source": "after"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("non-file history entry was accepted as file restore source: %d %s", w.Code, w.Body.String())
	}
}
