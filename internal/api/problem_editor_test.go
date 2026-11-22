package api

import (
	"encoding/json"
	"github.com/google/uuid"
	"hsoj/internal/problem"
	"testing"
)

func TestProblemEditorSnapshotPermissionsAndLazyHistory(t *testing.T) {
	server := fixServer(t)
	owner, ownerToken := fixUser(t, server, "snapshot-owner@example.com")
	reader, readerToken := fixUser(t, server, "snapshot-editor@example.com")
	_, outsiderToken := fixUser(t, server, "snapshot-outsider@example.com")
	slug := mustCreateProblem(t, server, owner, "snapshot-problem", uuid.Nil, false, false)
	if _, err := putStatementBranch(server.problemService, owner, slug, "zh-CN", problem.LocalizedContent{Branch: "zh-CN", Title: "Current draft", Statement: "Latest content"}, "edit"); err != nil {
		t.Fatal(err)
	}
	if _, err := grantProblem(server.problemService, owner, slug, problem.GrantInput{Subject: problem.SubjectUser, SubjectID: reader, Permission: problem.PermissionEdit, Effect: problem.EffectAllow, Reason: "delegate editing"}); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{ownerToken, readerToken} {
		response := doJSON(t, server, "GET", "/problems/"+slug+"/editor", token, "")
		if response.Code != 200 {
			t.Fatal(response.Code, response.Body.String())
		}
		var envelope struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		json.Unmarshal(response.Body.Bytes(), &envelope)
		for _, key := range []string{"revisions", "grants", "stats", "myStatus"} {
			if _, ok := envelope.Data[key]; ok {
				t.Fatal("unexpected snapshot field", key)
			}
		}
		var permissions problem.ProblemPermissions
		json.Unmarshal(envelope.Data["permissions"], &permissions)
		if !permissions.Edit || permissions.AssignPermissions != (token == ownerToken) {
			t.Fatal("incorrect permissions", permissions)
		}
		history := doJSON(t, server, "GET", "/problems/"+slug+"/history/statement", token, "")
		if history.Code != 200 {
			t.Fatal("history unavailable", history.Code)
		}
	}
	if response := doJSON(t, server, "GET", "/problems/"+slug+"/editor", outsiderToken, ""); response.Code != 404 {
		t.Fatal("snapshot exposed", response.Code)
	}
}

func TestProblemEditorPublishExpectedRevisions(t *testing.T) {
	server := fixServer(t)
	owner, ownerToken := fixUser(t, server, "publish-owner@example.com")
	collaborator, collaboratorToken := fixUser(t, server, "publish-collab@example.com")
	slug := mustCreateProblem(t, server, owner, "publish-sections", uuid.Nil, false, false)

	// Granting ACL advances ACL revision without blocking draft publication.
	if _, err := grantProblem(server.problemService, owner, slug, problem.GrantInput{
		Subject:    problem.SubjectUser,
		SubjectID:  collaborator,
		Permission: problem.PermissionEdit,
		Effect:     problem.EffectAllow,
		Reason:     "add collaborator",
	}); err != nil {
		t.Fatal(err)
	}

	// Legacy single expectedRevision field is rejected.
	if resp := doJSON(t, server, "POST", "/problems/"+slug+"/publish", ownerToken, `{"expectedRevision":1,"reason":"legacy"}`); resp.Code != 400 {
		t.Fatalf("expected 400 for legacy expectedRevision, got %d %s", resp.Code, resp.Body.String())
	}

	// Collaborator edits statement, bumping statement section version 1 -> 2.
	patchResp := doJSON(t, server, "PATCH", "/problems/"+slug+"/editor", collaboratorToken,
		`{"expectedRevisions":{"statement":1},"branches":[{"branch":"Default","title":"Collaborator edit"}],"reason":"edit statement"}`)
	if patchResp.Code != 200 {
		t.Fatalf("patch failed: %d %s", patchResp.Code, patchResp.Body.String())
	}

	// Publishing with stale statement section version returns 409 revision_conflict.
	staleResp := doJSON(t, server, "POST", "/problems/"+slug+"/publish", ownerToken,
		`{"expectedRevisions":{"statement":1,"config":1,"testdata":1},"reason":"stale publish"}`)
	if staleResp.Code != 409 {
		t.Fatalf("expected 409 for stale publish, got %d %s", staleResp.Code, staleResp.Body.String())
	}

	// Publishing with matching statement/config/testdata versions succeeds even without acl.
	okResp := doJSON(t, server, "POST", "/problems/"+slug+"/publish", ownerToken,
		`{"expectedRevisions":{"statement":2,"config":1,"testdata":1},"reason":"publish synced"}`)
	if okResp.Code != 200 {
		t.Fatalf("expected 200 for synced publish, got %d %s", okResp.Code, okResp.Body.String())
	}
}
