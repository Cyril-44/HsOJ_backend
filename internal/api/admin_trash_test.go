package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"hsoj/internal/problem"
)

// Problem recycle bin: platform-admin-only listing of retracted problems,
// newest deletion first, with locale-aware titles and q filtering.
func TestAdminProblemTrash(t *testing.T) {
	s := fixServer(t)
	adminID, adminToken := fixUser(t, s, "trash-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	ownerID, ownerToken := fixUser(t, s, "trash-owner@hsoj.local")
	if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "trash-live", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Live"}}, TypeCode: "traditional",
		Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}

	// Two problems deleted at distinct times with distinct reasons and
	// bilingual titles (created via zh-CN + en-US locales).
	makeDeleted := func(slug, zhTitle, enTitle, reason string, delay time.Duration) string {
		t.Helper()
		created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
			Slug: slug, Branches: []problem.LocalizedContent{{Branch: "zh-CN", Title: zhTitle}}, TypeCode: "traditional",
			Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
		})
		if err != nil {
			t.Fatal(err)
		}
		en := problem.LocalizedContent{Branch: "en-US", Language: "en-US", Title: enTitle, Statement: "x"}
		zh := created.CurrentRevision.Branches[0]
		zh.Language = "zh-CN"
		if _, err := s.problemService.UpdateProblem(ownerID, slug, problem.ProblemUpdate{
			Branches: &[]problem.LocalizedContent{zh, en},
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(delay)
		deleted, err := s.problemService.DeleteProblemWithResult(ownerID, slug, reason)
		if err != nil {
			t.Fatal(err)
		}
		return deleted.ArchivedSlug
	}
	oldArchivedSlug := makeDeleted("trash-old", "旧题目", "Old Problem", "题目内容过时", 15*time.Millisecond)
	newArchivedSlug := makeDeleted("trash-new", "新题目", "New Problem", "重复题目", 15*time.Millisecond)

	// Non-admins are rejected.
	if record := doJSON(t, s, http.MethodGet, "/admin/problems/trash", ownerToken, ""); record.Code != http.StatusForbidden {
		t.Fatalf("non-admin trash: %d %s", record.Code, record.Body.String())
	}
	// Anonymous is rejected by the bearer gate.
	if record := doJSON(t, s, http.MethodGet, "/admin/problems/trash", "", ""); record.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous trash: %d", record.Code)
	}

	// Admin listing: newest first, locale-matched titles, actor/reason.
	fetch := func(accept, q string) []map[string]any {
		t.Helper()
		path := "/admin/problems/trash"
		if q != "" {
			path += "?q=" + url.QueryEscape(q)
		}
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+adminToken)
		if accept != "" {
			request.Header.Set("Accept-Language", accept)
		}
		record := httptest.NewRecorder()

		s.Router().ServeHTTP(record, request)
		if record.Code != http.StatusOK {
			t.Fatalf("trash list: %d %s", record.Code, record.Body.String())
		}
		var parsed struct {
			Data struct {
				Items []map[string]any `json:"items"`
			} `json:"data"`
		}
		if err := json.Unmarshal(record.Body.Bytes(), &parsed); err != nil {
			t.Fatal(err)
		}
		return parsed.Data.Items
	}

	items := fetch("zh-CN", "")
	if len(items) != 2 {
		t.Fatalf("trash size: %d", len(items))
	}
	if items[0]["slug"] != newArchivedSlug || items[1]["slug"] != oldArchivedSlug {
		t.Fatalf("deletion ordering: %v %v", items[0]["slug"], items[1]["slug"])
	}
	if items[0]["title"] != "新题目" {
		t.Fatalf("zh title: %v", items[0]["title"])
	}
	if items[0]["deletedBy"] != ownerID.String() {
		t.Fatalf("deletedBy must be the deleting actor: %v", items[0]["deletedBy"])
	}
	reason, ok := items[0]["reason"].(string)
	if !ok || !strings.Contains(reason, "重复题目") {
		t.Fatalf("reason: %v", items[0]["reason"])
	}
	if items[0]["deletedAt"] == nil || items[0]["deletedAt"] == "" {
		t.Fatalf("deletedAt missing: %v", items[0])
	}

	// English preference via Accept-Language.
	items = fetch("en-US;q=0.9, zh-CN;q=0.5", "")
	if items[0]["title"] != "New Problem" {
		t.Fatalf("en title via Accept-Language: %v", items[0]["title"])
	}

	// q filters on slug and title (case-insensitive).
	if items = fetch("", oldArchivedSlug); len(items) != 1 || items[0]["slug"] != oldArchivedSlug {
		t.Fatalf("slug filter: %v", items)
	}
	if items = fetch("", "new problem"); len(items) != 1 || items[0]["slug"] != newArchivedSlug {
		t.Fatalf("title filter: %v", items)
	}
	if items = fetch("", "no-match-xyz"); len(items) != 0 {
		t.Fatalf("no-match filter: %v", items)
	}

	// Live problems never appear.
	if items = fetch("", "trash-live"); len(items) != 0 {
		t.Fatalf("live problem leaked into trash: %v", items)
	}
	if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "trash-old", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Replacement"}}, TypeCode: "traditional",
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatalf("original slug was not released on archive: %v", err)
	}

	// Restore removes the entry from the bin.
	if _, err := s.problemService.RestoreProblem(ownerID, newArchivedSlug, "恢复误删"); !errors.Is(err, problem.ErrUnauthorized) {
		t.Fatalf("problem owner restore was not rejected as unauthorized: %v", err)
	}
	if _, err := s.problemService.RestoreProblem(adminID, newArchivedSlug, "恢复误删"); err != nil {
		t.Fatal(err)
	}
	if items = fetch("", ""); len(items) != 1 || items[0]["slug"] != oldArchivedSlug {
		t.Fatalf("restored problem still listed: %v", items)
	}
}
