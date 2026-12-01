package api

import (
	"github.com/google/uuid"
	"hsoj/internal/problem"
	"mime/multipart"
	"net/http/httptest"
	"testing"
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
