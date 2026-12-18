package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
)

func TestTransferProblemOwnershipHTTP(t *testing.T) {
	s := New(config.Config{AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "a", JWTRefreshSecret: "r"})
	closeFixture(t, s)
	siteOwner, siteToken := fixUser(t, s, "site@example.test")
	admin, adminToken := fixUser(t, s, "admin@example.test")
	author, authorToken := fixUser(t, s, "author@example.test")
	recipient, recipientToken := fixUser(t, s, "recipient@example.test")
	moderator, modToken := fixUser(t, s, "moderator@example.test")
	for id, role := range map[uuid.UUID]string{admin: "admin", moderator: "moderator"} {
		if err := s.auth.SetRole(id, role); err != nil {
			t.Fatal(err)
		}
	}
	if !s.auth.IsSiteOwner(siteOwner) || s.auth.IsSiteOwner(admin) {
		t.Fatal("admin and Site Owner must be distinct")
	}
	slug := mustCreateProblem(t, s, author, "transfer-owner", uuid.Nil, false, false)
	before, err := s.problemService.Editor(author, slug)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"expectedProblemId": before.ID, "expectedRevision": 0, "expectedOwnerId": author, "newOwnerId": recipient, "reason": "change author"}
	patch := func(token, key string, status int) {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPatch, "/problems/"+slug+"/owner", bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("expected %d, got %d: %s", status, rec.Code, rec.Body.String())
		}
	}
	for _, token := range []string{authorToken, adminToken, modToken, recipientToken} {
		patch(token, uuid.NewString(), http.StatusForbidden)
	}
	delete(body, "expectedRevision")
	patch(siteToken, uuid.NewString(), http.StatusBadRequest)
	body["expectedRevision"] = 0
	body["newOwnerId"] = author
	patch(siteToken, uuid.NewString(), http.StatusBadRequest)
	body["newOwnerId"] = uuid.New()
	patch(siteToken, uuid.NewString(), http.StatusBadRequest)
	body["newOwnerId"] = recipient
	body["expectedProblemId"] = uuid.New()
	patch(siteToken, uuid.NewString(), http.StatusConflict)
	body["expectedProblemId"] = before.ID
	body["expectedOwnerId"] = admin
	patch(siteToken, uuid.NewString(), http.StatusConflict)
	body["expectedOwnerId"] = author
	key := uuid.NewString()
	patch(siteToken, key, http.StatusOK)
	patch(siteToken, key, http.StatusOK)
	patch(siteToken, uuid.NewString(), http.StatusConflict)
	after, err := s.problemService.Editor(recipient, slug)
	if err != nil || after.OwnerID != recipient || after.SectionVersions.ACL != 1 || before.PublishedRevisionID != after.PublishedRevisionID || after.CurrentRevision.CreatedBy != before.CurrentRevision.CreatedBy {
		t.Fatalf("transfer did not preserve content: %v", err)
	}
	if s.problemService.Can(author, slug, problem.PermissionManage) || !s.problemService.Can(recipient, slug, problem.PermissionManage) {
		t.Fatal("owner rights did not move")
	}
}
