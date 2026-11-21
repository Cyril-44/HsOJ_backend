package api

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
	"mime/multipart"
	"net/http/httptest"
	"testing"
)

func TestProblemFileOperationHistoryAndWholeRestore(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "history-owner@files.local")
	_, viewer := fixUser(t, s, "history-viewer@files.local")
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
	page := func() problem.HistoryPage {
		t.Helper()
		data, err := s.problemService.History(owner, slug, "files", 1, 20)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	history := page()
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
	if w := doJSON(t, s, "GET", path+"/files", viewer, ""); w.Code != 404 {
		t.Fatal("reader accessed editor history", w.Code)
	}
	w := doJSON(t, s, "GET", path+"/files", token, "")
	var detail struct {
		Data struct {
			Items   []storage.FileRecord
			Changes []storage.ProblemFileChange
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Data.Items) != 2 || len(detail.Data.Changes) != 2 {
		t.Fatal("snapshot or grouped changes lost", w.Body.String())
	}
	ids := []string{detail.Data.Items[0].ID, detail.Data.Items[1].ID}
	paths := []string{detail.Data.Items[0].Path, detail.Data.Items[1].Path}
	if w := requestDeleteBatch(t, s, "/problems/"+slug+"/files/delete-batch", token, "", ids); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if page().Total != 2 {
		t.Fatal("batch delete split")
	}
	editor, _ := s.problemService.Editor(owner, slug)
	if w := problemTreeHTTPWrite(t, s, "POST", path+"/files/restore", token, editor.SectionVersions.Testdata-1, map[string]any{"paths": paths, "reason": "restore files"}); w.Code != 409 {
		t.Fatal("stale restore accepted", w.Code)
	}
	if w := problemTreeHTTPWrite(t, s, "POST", path+"/files/restore", token, editor.SectionVersions.Testdata, map[string]any{"paths": paths, "reason": "restore files"}); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(s.storageService.ProblemFiles(slug)) != 2 || page().Total != 3 {
		t.Fatal("restore lost manifest or rewrote history")
	}
	for _, id := range ids {
		if raw, err := s.storageService.Get(context.Background(), id); err != nil || raw != "immutable" {
			t.Fatal("historical bytes lost")
		}
	}
	mustCreateProblem(t, s, owner, "other-history", uuid.Nil, false, false)
	if w := doJSON(t, s, "GET", "/problems/other-history/history/testdata/"+selectedSection.ID.String()+"/files", token, ""); w.Code != 404 {
		t.Fatal("cross-problem history", w.Code)
	}
}
