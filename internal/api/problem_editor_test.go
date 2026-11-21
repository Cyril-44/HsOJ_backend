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
