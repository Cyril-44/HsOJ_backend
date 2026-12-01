package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRenameProblemHTTPRequiresExplicitLinkLossAndReturnsSlugs(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "slug-owner@example.com")
	oldSlug := mustCreateProblem(t, s, owner, "slug-before", uuid.Nil, false, false)
	problemBefore, err := s.problemService.Editor(owner, oldSlug)
	if err != nil {
		t.Fatal(err)
	}
	request := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/problems/"+oldSlug+"/slug", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", uuid.NewString())
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		return rec
	}
	invalid := request(`{"slug":"slug-after","expectedProblemId":"` + problemBefore.ID.String() + `","confirmLinkLoss":false,"reason":"rename"}`)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("missing explicit link-loss confirmation: %d %s", invalid.Code, invalid.Body.String())
	}

	changed := request(`{"slug":"slug-after","expectedProblemId":"` + problemBefore.ID.String() + `","confirmLinkLoss":true,"reason":"rename"}`)
	if changed.Code != http.StatusOK {
		t.Fatalf("rename failed: %d %s", changed.Code, changed.Body.String())
	}
	var envelope struct {
		Data struct {
			ID           uuid.UUID `json:"id"`
			PreviousSlug string    `json:"previousSlug"`
			Slug         string    `json:"slug"`
		} `json:"data"`
	}
	if err := json.Unmarshal(changed.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Data.ID != problemBefore.ID || envelope.Data.PreviousSlug != oldSlug || envelope.Data.Slug != "slug-after" {
		t.Fatalf("unexpected rename result: %+v", envelope.Data)
	}
}

func TestDeleteProblemHTTPReturnsArchivedSlug(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "slug-delete-owner@example.com")
	slug := mustCreateProblem(t, s, owner, "slug-delete-before", uuid.Nil, false, false)
	req := httptest.NewRequest(http.MethodDelete, "/problems/"+slug, strings.NewReader(`{"reason":"remove obsolete problem"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", uuid.NewString())
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", rec.Code, rec.Body.String())
	}
	var envelope struct {
		Data struct {
			Deleted      bool   `json:"deleted"`
			ArchivedSlug string `json:"archivedSlug"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if !envelope.Data.Deleted || envelope.Data.ArchivedSlug == "" || envelope.Data.ArchivedSlug == slug {
		t.Fatalf("unexpected delete response: %+v", envelope.Data)
	}
}
