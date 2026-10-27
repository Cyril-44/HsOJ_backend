package api

import (
	"encoding/json"
	"github.com/google/uuid"
	"hsoj/internal/problem"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func testProblemGrants(public bool, recipient uuid.UUID) []problem.GrantInput {
	if !public {
		return nil
	}
	return []problem.GrantInput{{Subject: problem.SubjectDomain, SubjectID: recipient, Permission: problem.PermissionView, Effect: problem.EffectAllow}}
}

// Tests use the current editor revision exactly as the browser file queue does.
func withTestEditorVersion(s *Server, r *http.Request) {
	if r.Header.Get("If-Match") != "" || r.Method == "GET" || !strings.HasPrefix(r.URL.Path, "/problems/") || !strings.Contains(r.URL.Path, "/files") {
		return
	}
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) < 3 {
		return
	}
	actor, _ := s.auth.ParseAccess(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	version := 1
	if editor, err := s.problemService.Editor(actor, parts[2]); err == nil {
		version = editor.Version
	}
	r.Header.Set("If-Match", strconv.Itoa(version))
}

func patchEditorJSON(t *testing.T, s *Server, slug, token, changes string) *httptest.ResponseRecorder {
	t.Helper()
	var input map[string]any
	if err := json.Unmarshal([]byte(changes), &input); err != nil {
		t.Fatal(err)
	}
	actor, _ := s.auth.ParseAccess(token)
	editor, err := s.problemService.Editor(actor, slug)
	if err != nil {
		t.Fatal(err)
	}
	input["expectedRevision"] = editor.Version
	if input["reason"] == nil {
		input["reason"] = "test editor write"
	}
	raw, _ := json.Marshal(input)
	return doJSON(t, s, "PATCH", "/problems/"+slug+"/editor", token, string(raw))
}
