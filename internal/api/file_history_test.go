package api

import (
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func TestProblemFileOperationHistoryGroupingAndLegacyRouteRemoval(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "history-owner@files.local")
	slug := "upload-batch"
	mustCreateProblem(t, s, owner, slug, uuid.Nil, true, false)
	operation := uuid.NewString()
	for _, name := range []string{"1.in", "2.in"} {
		r, _ := batchUploadRequest(t, token, func(form *multipart.Writer) {
			form.WriteField("operationId", operation)
			writeBatchPart(t, form, name, "immutable")
		})
		withTestEditorVersion(s, r)
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, r)
		if w.Code != 201 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	history, err := s.problemService.History(owner, slug, "files", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if history.Total != 1 || history.Items[0].FileCount != 0 && history.Items[0].FileCount != 2 {
		t.Fatalf("chunks split: %+v", history)
	}
	selected := history.Items[0]
	sectionHistory, err := s.problemService.SectionHistory(owner, slug, "testdata", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	var selectedSection problem.SectionRevision
	for _, item := range sectionHistory.Items {
		if item.SourceRevisionID == selected.ID {
			selectedSection = item
		}
	}
	if selectedSection.ID == uuid.Nil {
		t.Fatal("testdata section history omitted file operation source")
	}
	path := "/problems/" + slug + "/history/testdata/" + selectedSection.ID.String()
	if w := doJSON(t, s, "GET", path+"/files", token, ""); w.Code != 404 {
		t.Fatalf("removed testdata files history route returned %d", w.Code)
	}
}

func TestUnifiedTestdataHistoryDetailAndSelectiveFileRestore(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "selective-owner@files.local")
	_, strangerToken := fixUser(t, s, "selective-stranger@files.local")
	slug := mustCreateProblem(t, s, owner, "selective-restore", uuid.Nil, false, false)

	f1 := commitProblemTreeFixture(t, s, owner, slug, "1.in", "first-input")
	f2 := commitProblemTreeFixture(t, s, owner, slug, "2.in", "deleted-input-v1")

	currentVersion := func() int {
		t.Helper()
		snap, err := s.problemService.Editor(owner, slug)
		if err != nil {
			t.Fatal(err)
		}
		return snap.SectionVersions.Testdata
	}

	// Delete 2.in via file tree operations, then upload 3.in afterwards.
	delResp := problemTreeHTTPWrite(
		t, s, http.MethodPost,
		"/problems/"+slug+"/files/operations", token, currentVersion(),
		map[string]any{"action": "delete", "entryIds": []string{f2.ID}, "reason": "accidentally deleted 2.in"},
	)
	if delResp.Code != http.StatusOK {
		t.Fatalf("delete 2.in: %d %s", delResp.Code, delResp.Body.String())
	}
	commitProblemTreeFixture(t, s, owner, slug, "3.in", "third-input")

	// Locate the deletion section revision from unified testdata history.
	historyPage, err := s.problemService.SectionHistory(owner, slug, "testdata", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	var deleteRev problem.SectionRevision
	for _, item := range historyPage.Items {
		if strings.Contains(item.Reason, "accidentally deleted 2.in") {
			deleteRev = item
			break
		}
	}
	if deleteRev.ID == uuid.Nil {
		t.Fatalf("missing delete section revision in %+v", historyPage.Items)
	}

	// Inspect unified detail endpoint: includes files (after), beforeFiles, and delete change.
	detailPath := "/problems/" + slug + "/history/testdata/" + deleteRev.ID.String()
	detailResp := doJSON(t, s, http.MethodGet, detailPath, token, "")
	if detailResp.Code != http.StatusOK {
		t.Fatalf("detail GET: %d %s", detailResp.Code, detailResp.Body.String())
	}
	var detailEnvelope struct {
		Data struct {
			Version int `json:"version"`
			Data    struct {
				Files       []storage.FileRecord        `json:"files"`
				BeforeFiles []storage.FileRecord        `json:"beforeFiles"`
				Changes     []storage.ProblemFileChange `json:"changes"`
			} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(detailResp.Body.Bytes(), &detailEnvelope); err != nil {
		t.Fatal(err)
	}
	if len(detailEnvelope.Data.Data.Files) != 1 || detailEnvelope.Data.Data.Files[0].Path != "1.in" {
		t.Fatalf("unexpected after files: %+v", detailEnvelope.Data.Data.Files)
	}
	if len(detailEnvelope.Data.Data.BeforeFiles) != 2 {
		t.Fatalf("unexpected before files: %+v", detailEnvelope.Data.Data.BeforeFiles)
	}
	if len(detailEnvelope.Data.Data.Changes) != 1 || detailEnvelope.Data.Data.Changes[0].Kind != "delete" || detailEnvelope.Data.Data.Changes[0].Before == nil || detailEnvelope.Data.Data.Changes[0].Before.Path != "2.in" {
		t.Fatalf("unexpected changes: %+v", detailEnvelope.Data.Data.Changes)
	}

	restorePath := detailPath + "/restore"
	ver := currentVersion()
	postRestore := func(tok, target string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		raw, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return doJSON(t, s, http.MethodPost, target, tok, string(raw))
	}

	// Unauthorized user gets 404.
	if unauth := postRestore(strangerToken, restorePath, map[string]any{
		"expectedRevision": ver,
		"reason":           "unauthorized",
		"paths":            []string{"2.in"},
		"source":           "before",
	}); unauth.Code != http.StatusNotFound {
		t.Fatalf("unauthorized selective restore status=%d want 404", unauth.Code)
	}

	// Non-testdata sections reject paths option.
	stmtHistory, err := s.problemService.SectionHistory(owner, slug, "statement", 1, 20)
	if err != nil || len(stmtHistory.Items) == 0 {
		t.Fatalf("statement history: %v", err)
	}
	if badSection := postRestore(token, "/problems/"+slug+"/history/statement/"+stmtHistory.Items[0].ID.String()+"/restore", map[string]any{
		"expectedRevision": 1,
		"reason":           "invalid",
		"paths":            []string{"2.in"},
	}); badSection.Code != http.StatusBadRequest {
		t.Fatalf("statement selective restore status=%d want 400", badSection.Code)
	}

	// Stale expectedRevision returns 409 revision_conflict.
	if stale := postRestore(token, restorePath, map[string]any{
		"expectedRevision": ver - 1,
		"reason":           "stale restore",
		"paths":            []string{"2.in"},
		"source":           "before",
	}); stale.Code != http.StatusConflict || treeHTTPErrorCode(t, stale) != "revision_conflict" {
		t.Fatalf("stale restore=%d %s", stale.Code, stale.Body.String())
	}

	// Restore ONLY 2.in from before snapshot; 3.in must stay intact!
	restoreResp := postRestore(token, restorePath, map[string]any{
		"expectedRevision": ver,
		"reason":           "restore accidentally deleted 2.in",
		"paths":            []string{"2.in"},
		"source":           "before",
	})
	if restoreResp.Code != http.StatusOK {
		t.Fatalf("selective restore: %d %s", restoreResp.Code, restoreResp.Body.String())
	}
	var ackEnvelope struct {
		Data problem.EditorAcknowledgement `json:"data"`
	}
	if err := json.Unmarshal(restoreResp.Body.Bytes(), &ackEnvelope); err != nil {
		t.Fatal(err)
	}
	if ackEnvelope.Data.SectionVersions.Testdata != ver+1 {
		t.Fatalf("testdata version=%d want=%d", ackEnvelope.Data.SectionVersions.Testdata, ver+1)
	}
	liveFiles := s.storageService.ProblemFiles(slug)
	livePaths := map[string]bool{}
	for _, f := range liveFiles {
		livePaths[f.Path] = true
	}
	for _, want := range []string{"1.in", "2.in", "3.in"} {
		if !livePaths[want] {
			t.Fatalf("missing %s after selective restore; got %+v", want, livePaths)
		}
	}

	// Modify 1.in so restoring 1.in from historical snapshot collides unless replace=true.
	commitProblemTreeFixture(t, s, owner, slug, "1.in", "first-input-v2")
	ver = currentVersion()
	collideResp := postRestore(token, restorePath, map[string]any{
		"expectedRevision": ver,
		"reason":           "collide check",
		"paths":            []string{"1.in"},
		"source":           "after",
	})
	if collideResp.Code != http.StatusConflict || treeHTTPErrorCode(t, collideResp) != "path_exists" {
		t.Fatalf("collision status=%d body=%s", collideResp.Code, collideResp.Body.String())
	}
	replaceResp := postRestore(token, restorePath, map[string]any{
		"expectedRevision": ver,
		"reason":           "replace 1.in",
		"paths":            []string{"1.in"},
		"source":           "after",
		"replace":          true,
	})
	if replaceResp.Code != http.StatusOK {
		t.Fatalf("replace restore: %d %s", replaceResp.Code, replaceResp.Body.String())
	}
	replacedSnapshot, err := s.storageService.ProblemFilesAt(context.Background(), slug, s.problemService.CurrentFileManifest(slug))
	if err != nil {
		t.Fatal(err)
	}
	var gotF1 string
	for _, item := range replacedSnapshot {
		if item.Path == "1.in" {
			gotF1 = item.ID
		}
	}
	if gotF1 != f1.ID {
		t.Fatalf("replaced 1.in file ID=%s want original %s", gotF1, f1.ID)
	}
}
