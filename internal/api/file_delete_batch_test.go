package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func requestDeleteBatch(t *testing.T, s *Server, path, token, action string, ids []string) *httptest.ResponseRecorder {
	t.Helper()
	field := "fileIds"
	if strings.HasPrefix(path, "/drives/") {
		field = "nodeIds"
	}
	raw, _ := json.Marshal(map[string]any{field: ids, "reason": "batch fixture"})
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	if action != "" {
		r.Header.Set("X-Recaptcha-Token", action)
	}
	r.Header.Set("Idempotency-Key", uuid.NewString())
	w := httptest.NewRecorder()

	withTestEditorVersion(s, r)
	s.Router().ServeHTTP(w, r)
	return w
}
func deleteFixtureFiles(t *testing.T, s *Server, owner uuid.UUID, slug string, n int) []string {
	t.Helper()
	ids := []string{}
	for i := 0; i < n; i++ {
		f, err := s.storageService.PutNamed(context.Background(), storage.ProblemFile, owner, slug, fmt.Sprintf("cases/%d.in", i), "original bytes", "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, f.ID)
	}
	return ids
}
func TestProblemFileDeleteBatchOneVerification(t *testing.T) {
	s, token, calls := captchaBatchServer(t)
	owner, _ := s.auth.ParseAccess(token)
	mustCreateProblem(t, s, owner, "delete-batch", uuid.Nil, false, false)
	ids := deleteFixtureFiles(t, s, owner, "delete-batch", 60)
	w := requestDeleteBatch(t, s, "/problems/delete-batch/files/delete-batch", token, "problem_write", append(ids, ids[0]))
	if w.Code != 200 || calls.Load() != 1 {
		t.Fatalf("status=%d checks=%d %s", w.Code, calls.Load(), w.Body.String())
	}
	var result struct {
		Data struct {
			Count int      `json:"count"`
			IDs   []string `json:"fileIds"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.Count != 60 || len(result.Data.IDs) != 60 {
		t.Fatal("UUID deduplication lost the selection")
	}
	if len(s.storageService.ProblemFiles("delete-batch")) != 0 {
		t.Fatal("partial deletion")
	}
	history, err := s.problemService.History(owner, "delete-batch", "files", 1, 100)
	if err != nil || len(history.Items) != 61 || history.Items[0].Action != "files_delete" {
		t.Fatalf("whole-operation history: %+v %v", history, err)
	}
	if err := func() error {
		editor, err := s.problemService.Editor(owner, "delete-batch")
		if err != nil {
			return err
		}
		_, err = s.problemService.RestoreEditor(owner, "delete-batch", history.Items[1].ID, editor.Version, []string{"files"}, "restore file space")
		return err
	}(); err != nil {
		t.Fatal(err)
	}
	if len(s.storageService.ProblemFiles("delete-batch")) != 60 {
		t.Fatal("whole-space restore lost files")
	}
	for _, id := range ids {
		raw, err := s.storageService.Get(context.Background(), id)
		if err != nil || raw != "original bytes" {
			t.Fatal("immutable bytes lost")
		}
	}
}
func TestProblemFileDeleteBatchRejectsWholeSelection(t *testing.T) {
	for _, mode := range []string{"foreign", "missing", "malformed", "oversized", "empty", "referenced", "historical-judge-code", "viewer"} {
		t.Run(mode, func(t *testing.T) {
			s := fixServer(t)
			owner, token := fixUser(t, s, "owner@delete.local")
			mustCreateProblem(t, s, owner, "delete-batch", uuid.Nil, false, false)
			ids := deleteFixtureFiles(t, s, owner, "delete-batch", 2)
			want := 400
			switch mode {
			case "foreign":
				mustCreateProblem(t, s, owner, "other-problem", uuid.Nil, false, false)
				other := deleteFixtureFiles(t, s, owner, "other-problem", 1)
				ids = append(ids, other[0])
				want = 404
			case "missing":
				ids = append(ids, uuid.NewString())
				want = 404
			case "malformed":
				ids = append(ids, "not-a-uuid")
			case "oversized":
				for len(ids) <= storage.MaxDeleteBatch {
					ids = append(ids, ids[0])
				}
			case "empty":
				ids = nil
			case "referenced":
				payload := fmt.Sprintf(`{"groups":[{"name":"default","cases":[{"type":"traditional","input":{"fileId":%q},"expectedOutput":{"fileId":%q}}]}]}`, ids[1], ids[1])
				if w := patchEditorJSON(t, s, "delete-batch", token, `{"testdata":`+payload+`}`); w.Code != 200 {
					t.Fatal(w.Code, w.Body.String())
				}
				want = 409
			case "historical-judge-code":
				cfg := map[string]any{"wrap": map[string]any{"prepend": map[string]any{"fileId": ids[1]}}}
				if _, err := s.problemService.UpdateProblem(owner, "delete-batch", problem.ProblemUpdate{TypeConfig: &cfg, Reason: "code fixture"}); err != nil {
					t.Fatal(err)
				}
				cfg = map[string]any{}
				if _, err := s.problemService.UpdateProblem(owner, "delete-batch", problem.ProblemUpdate{TypeConfig: &cfg, Reason: "later code fixture"}); err != nil {
					t.Fatal(err)
				}
				want = 409
			case "viewer":
				viewer, viewerToken := fixUser(t, s, "viewer@delete.local")
				if _, err := s.problemService.BatchGrants(owner, "delete-batch", problem.BatchGrantInput{Subjects: []problem.GrantSubject{{Kind: problem.SubjectUser, ID: viewer}}, Permissions: []problem.Permission{problem.PermissionView}, Effect: "allow", Reason: "reader fixture"}); err != nil {
					t.Fatal(err)
				}
				token = viewerToken
				want = 403
			}
			w := requestDeleteBatch(t, s, "/problems/delete-batch/files/delete-batch", token, "", ids)
			if w.Code != want {
				t.Fatalf("got %d want %d: %s", w.Code, want, w.Body.String())
			}
			if len(s.storageService.ProblemFiles("delete-batch")) != 2 {
				t.Fatal("failed batch deleted a prefix")
			}
		})
	}
}
func TestDeleteBatchCaptchaCannotBeSkipped(t *testing.T) {
	s, token, calls := captchaBatchServer(t)
	owner, _ := s.auth.ParseAccess(token)
	mustCreateProblem(t, s, owner, "delete-batch", uuid.Nil, false, false)
	ids := deleteFixtureFiles(t, s, owner, "delete-batch", 2)
	for _, action := range []string{"", "file_write"} {
		w := requestDeleteBatch(t, s, "/problems/delete-batch/files/delete-batch", token, action, ids)
		if w.Code != 403 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if calls.Load() != 1 || len(s.storageService.ProblemFiles("delete-batch")) != 2 {
		t.Fatal("unverified deletion mutated files")
	}
}
func TestDriveDeleteBatchOneVerificationAndOwnerBoundary(t *testing.T) {
	s, token, calls := captchaBatchServer(t)
	owner, _ := s.auth.ParseAccess(token)
	for i := 0; i < 20; i++ {
		createDriveFileForTest(t, s, owner, fmt.Sprintf("%d.txt", i), "history")
	}
	outsider, _ := fixUser(t, s, "other-drive@delete.local")
	foreign := createDriveFileForTest(t, s, outsider, "private.txt", "private")
	listed := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries", token, "")
	if listed.Code != http.StatusOK {
		t.Fatal(listed.Code, listed.Body.String())
	}
	items := driveEnvelopeData(t, listed)["items"].([]any)
	ids := make([]string, 0, len(items))
	for _, raw := range items {
		ids = append(ids, raw.(map[string]any)["id"].(string))
	}
	ids = append(ids, foreign.ID)
	postOperation := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/personal/drive/operations", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Recaptcha-Token", "file_write")
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, r)
		return w
	}
	staleSelection := append([]string(nil), ids...)
	raw, err := json.Marshal(map[string]any{"expectedRevision": 20, "action": "delete", "entryIds": staleSelection, "reason": "batch fixture"})
	if err != nil {
		t.Fatal(err)
	}
	w := postOperation(string(raw))
	if w.Code != 404 {
		t.Fatal(w.Code, w.Body.String())
	}
	listed = requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries", token, "")
	if !strings.Contains(listed.Body.String(), `"total":20`) {
		t.Fatalf("foreign selection partially deleted own files: %s", listed.Body.String())
	}
	before := calls.Load()
	ids = ids[:len(ids)-1]
	raw, err = json.Marshal(map[string]any{"expectedRevision": 20, "action": "delete", "entryIds": ids, "reason": "batch fixture"})
	if err != nil {
		t.Fatal(err)
	}
	w = postOperation(string(raw))
	if w.Code != http.StatusOK || calls.Load()-before != 1 {
		t.Fatalf("batch: %d %s", w.Code, w.Body.String())
	}
	listed = requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries", token, "")
	if !strings.Contains(listed.Body.String(), `"total":0`) {
		t.Fatalf("batch delete did not remove all selected entries: %s", listed.Body.String())
	}
	history := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/history", token, "")
	if !strings.Contains(history.Body.String(), `"total":21`) || !strings.Contains(history.Body.String(), `"action":"delete"`) {
		t.Fatalf("batch must append one whole-drive history operation: %s", history.Body.String())
	}
}
