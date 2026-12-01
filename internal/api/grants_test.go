package api

import (
	"bytes"
	"context"
	"encoding/json"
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
	slug := mustCreateProblem(t, s, owner, "grant-files", uuid.Nil, false, false)
	payload := fmt.Sprintf(`{"subjects":[{"kind":"user","id":%q}],"permissions":["edit"],"effect":"allow","expectedRevision":0,"reason":"delegate editing"}`, editor)
	if w := doJSON(t, s, http.MethodPost, "/problems/"+slug+"/acl", ownerToken, payload); w.Code != http.StatusOK {
		t.Fatalf("batch grant: %d %s", w.Code, w.Body.String())
	}
	history, err := s.problemService.ACL(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	if w := doJSON(t, s, http.MethodGet, "/problems/"+slug+"/acl/history", ownerToken, ""); w.Code != http.StatusNotFound {
		t.Fatalf("removed legacy acl history route returned %d", w.Code)
	}
	historyPath := "/problems/" + slug + "/history/acl/" + history.ID.String()
	response := doJSON(t, s, http.MethodGet, historyPath, ownerToken, "")
	if response.Code != 200 {
		t.Fatal("owner cannot inspect unified ACL history", response.Code, response.Body.String())
	}
	var section struct {
		Data struct {
			ID   uuid.UUID           `json:"id"`
			Data problem.ACLRevision `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &section); err != nil {
		t.Fatal(err)
	}
	if section.Data.ID != history.ID || len(section.Data.Data.Items) != 1 || section.Data.Data.Items[0].SubjectID != editor || section.Data.Data.Items[0].Permission != problem.PermissionEdit {
		t.Fatal("incorrect unified ACL snapshot", response.Body.String())
	}
	otherSlug := mustCreateProblem(t, s, owner, "other-acl-history", uuid.Nil, false, false)
	for _, test := range []struct {
		path, token string
		status      int
	}{
		{historyPath, "", 401},
		{historyPath, editorToken, 404},
		{"/problems/" + otherSlug + "/history/acl/" + history.ID.String(), ownerToken, 404},
		{"/problems/" + slug + "/history/acl/" + uuid.NewString(), ownerToken, 404},
		{"/problems/" + slug + "/history/acl/invalid", ownerToken, 400},
	} {
		if got := doJSON(t, s, http.MethodGet, test.path, test.token, ""); got.Code != test.status {
			t.Fatal("ACL history boundary", test.path, got.Code, got.Body.String())
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		path := "/problems/" + slug + "/acl"
		if method == http.MethodPost {
			path += ""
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
	r := httptest.NewRequest(http.MethodPost, "/personal/files/upload", body)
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
	if w := doJSON(t, s, http.MethodGet, "/personal/files/"+file.ID+"/raw", editorToken, ""); w.Code != http.StatusOK || w.Body.String() != "private data" {
		t.Fatalf("editor file download: %d %s", w.Code, w.Body.String())
	}
	// View permission alone must not expose private test files.
	acl, _ := s.problemService.ACL(owner, slug)
	ids := []uuid.UUID{}
	for _, g := range acl.Items {
		ids = append(ids, g.ID)
	}
	if _, err := s.problemService.BatchGrants(owner, slug, problem.BatchGrantInput{ExpectedRevision: acl.RevisionNo, RevokeIDs: ids, Reason: "revoke editing"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.BatchGrants(owner, slug, problem.BatchGrantInput{ExpectedRevision: acl.RevisionNo + 1, Subjects: []problem.GrantSubject{{Kind: problem.SubjectUser, ID: editor}}, Permissions: []problem.Permission{problem.PermissionView}, Effect: "allow", Reason: "reader only"}); err != nil {
		t.Fatal(err)
	}

	if w := doJSON(t, s, http.MethodGet, "/personal/files/"+file.ID+"/raw", editorToken, ""); w.Code != http.StatusForbidden {
		t.Fatalf("viewer file download: %d %s", w.Code, w.Body.String())
	}
}
