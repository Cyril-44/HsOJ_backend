package api

import (
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func TestProblemFileOperationHistoryAndWholeRestore(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "history-owner@files.local")
	_, viewer := fixUser(t, s, "history-viewer@files.local")
	mustCreateProblem(t, s, owner, "upload-batch", uuid.Nil, problem.VisibilityPublic, false)
	operation := uuid.NewString()
	upload := func(name string) {
		t.Helper()
		r, _ := batchUploadRequest(t, token, func(form *multipart.Writer) {
			form.WriteField("operationId", operation)
			writeBatchPart(t, form, name, "immutable")
		})
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, r)
		if w.Code != 201 {
			t.Fatalf("upload: %d %s", w.Code, w.Body.String())
		}
	}
	upload("1.in")
	upload("2.in")
	page := func() storage.ProblemFileHistoryPage {
		t.Helper()
		w := doJSON(t, s, "GET", "/problems/upload-batch/files/history", token, "")
		if w.Code != 200 {
			t.Fatalf("history: %d %s", w.Code, w.Body.String())
		}
		var out struct {
			Data storage.ProblemFileHistoryPage
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}
	history := page()
	if len(history.Items) != 1 || history.Items[0].ChangeCount != 2 || history.Items[0].FileCount != 2 {
		t.Fatalf("upload chunks were split: %+v", history)
	}
	for _, path := range []string{"/problems/upload-batch/files/history", "/problems/upload-batch/files/history/" + operation} {
		w := doJSON(t, s, "GET", path, viewer, "")
		if w.Code != 403 {
			t.Fatalf("viewer read history: %d %s", w.Code, w.Body.String())
		}
	}
	w := doJSON(t, s, "GET", "/problems/upload-batch/files/history/"+operation, token, "")
	var detail struct {
		Data storage.ProblemFileHistoryDetail
	}
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Data.Files) != 2 || len(detail.Data.Changes) != 2 {
		t.Fatalf("missing snapshot/delta: %s", w.Body.String())
	}
	ids := []string{detail.Data.Files[0].ID, detail.Data.Files[1].ID}
	w = requestDeleteBatch(t, s, "/problems/upload-batch/files/delete-batch", token, "", ids)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	history = page()
	if len(history.Items) != 2 || history.Items[0].Action != "delete" || history.Items[0].ChangeCount != 2 {
		t.Fatalf("batch delete was split: %+v", history)
	}
	path := "/problems/upload-batch/files/history/" + operation + "/restore"
	for _, tc := range []struct {
		token, body string
		code        int
	}{{viewer, `{"reason":"restore","expectedRevision":3}`, 403}, {token, `{"reason":"restore"}`, 400}, {token, `{"reason":"restore","expectedRevision":2}`, 409}, {token, `{"reason":"restore","expectedRevision":3}`, 200}} {
		w = doJSON(t, s, "POST", path, tc.token, tc.body)
		if w.Code != tc.code {
			t.Fatalf("restore expected %d got %d: %s", tc.code, w.Code, w.Body.String())
		}
	}
	if len(s.storageService.ProblemFiles("upload-batch")) != 2 {
		t.Fatal("whole restore lost files")
	}
	if len(page().Items) != 3 {
		t.Fatal("restore rewrote history")
	}
	for _, id := range ids {
		if raw, err := s.storageService.Get(context.Background(), id); err != nil || raw != "immutable" {
			t.Fatal("historical bytes lost")
		}
	}
	mustCreateProblem(t, s, owner, "other-history", uuid.Nil, problem.VisibilityPrivate, false)
	w = doJSON(t, s, "GET", "/problems/other-history/files/history/"+operation, token, "")
	if w.Code != 404 {
		t.Fatalf("cross-problem operation: %d %s", w.Code, w.Body.String())
	}

	if w = doJSON(t, s, "GET", "/problems/upload-batch/files/"+ids[0]+"/history", token, ""); w.Code != 404 {
		t.Fatal("obsolete per-file history endpoint remains")
	}
}
