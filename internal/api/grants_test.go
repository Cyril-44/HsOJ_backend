package api

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func TestDelegatedEditorCanUseFilesButCannotAssignPermissions(t *testing.T) {
	s := fixServer(t)
	owner, ownerToken := fixUser(t, s, "grant-owner@hsoj.local")
	editor, editorToken := fixUser(t, s, "grant-editor@hsoj.local")
	slug := mustCreateProblem(t, s, owner, "grant-files", uuid.Nil, problem.VisibilityPrivate, false)
	payload := fmt.Sprintf(`{"subjects":[{"kind":"user","id":%q}],"permissions":["edit"],"effect":"allow","reason":"delegate editing"}`, editor)
	if w := doJSON(t, s, http.MethodPost, "/problems/"+slug+"/grants/batch", ownerToken, payload); w.Code != http.StatusOK {
		t.Fatalf("batch grant: %d %s", w.Code, w.Body.String())
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		path := "/problems/" + slug + "/grants"
		if method == http.MethodPost {
			path += "/batch"
		}
		if w := doJSON(t, s, method, path, editorToken, payload); w.Code != http.StatusNotFound {
			t.Fatalf("editor permission administration: %d %s", w.Code, w.Body.String())
		}
	}
	if w := doJSON(t, s, http.MethodGet, "/problems/"+slug+"/files", editorToken, ""); w.Code != http.StatusOK {
		t.Fatalf("editor file list: %d %s", w.Code, w.Body.String())
	}
	body := &bytes.Buffer{}
	form := multipart.NewWriter(body)
	if err := form.WriteField("category", "testdata"); err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("problemSlug", slug); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile("file", "sample.in")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("42\n")); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/files/upload", body)
	r.Header.Set("Authorization", "Bearer "+editorToken)
	r.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("editor testdata upload: %d %s", w.Code, w.Body.String())
	}
	file, err := s.storageService.Put(context.Background(), storage.TestData, owner, slug, "private data", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if w := doJSON(t, s, http.MethodGet, "/files/"+file.ID+"/raw", editorToken, ""); w.Code != http.StatusOK || w.Body.String() != "private data" {
		t.Fatalf("editor file download: %d %s", w.Code, w.Body.String())
	}
	// View permission alone must not expose private test files.
	if _, err := s.problemService.BatchGrants(owner, slug, problem.BatchGrantInput{
		Subjects:    []problem.GrantSubject{{Kind: problem.SubjectUser, ID: editor}},
		Permissions: []problem.Permission{problem.PermissionEdit, problem.PermissionView}, Effect: "inherit", Reason: "revoke editing",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.BatchGrants(owner, slug, problem.BatchGrantInput{
		Subjects:    []problem.GrantSubject{{Kind: problem.SubjectUser, ID: editor}},
		Permissions: []problem.Permission{problem.PermissionView}, Effect: "allow", Reason: "reader only",
	}); err != nil {
		t.Fatal(err)
	}
	if w := doJSON(t, s, http.MethodGet, "/files/"+file.ID+"/raw", editorToken, ""); w.Code != http.StatusForbidden {
		t.Fatalf("viewer file download: %d %s", w.Code, w.Body.String())
	}
}
