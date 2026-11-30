package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
)

func TestSQLAdminSubmissionListFiltersAndPaging(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "admin-submissions-a", JWTRefreshSecret: "admin-submissions-r"})
	closeFixture(t, s)
	admin, adminToken := fixUser(t, s, uuid.NewString()+"@example.test")
	if _, err := s.stateStore.DB.Exec(`UPDATE auth.users SET role='admin' WHERE id=$1`, admin); err != nil {
		t.Fatal(err)
	}
	user, userToken := fixUser(t, s, uuid.NewString()+"@example.test")
	prefix := "adm-fixture-" + uuid.NewString()[:8]
	linkedProblem, err := s.problemService.CreateProblem(user, problem.ProblemInput{
		Slug: prefix, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Private submission fixture"}},
		TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	ids := make([]uuid.UUID, 0, 3)
	insert := func(kind, lang, status string, at time.Time) uuid.UUID {
		t.Helper()
		sid, rid := uuid.New(), uuid.New()
		ids = append(ids, sid)
		problemID := uuid.Nil
		if kind == "ordinary" {
			problemID = linkedProblem.ID
		}
		sub := map[string]any{"id": sid, "userId": user, "problemId": problemID, "problemSlug": prefix, "problemTitle": prefix, "language": lang, "currentRevisionId": rid, "createdAt": at, "temporary": kind == "temporary", "sharing": map[string]any{"isPublic": false}}
		if kind == "contest" {
			sub["contestId"] = uuid.New()
		}
		subJSON, _ := json.Marshal(map[string]any{"submission": sub, "source": "must-not-leak", "answers": []string{"secret-answer"}})
		if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.submissions(parent_id,id,data,updated_at) VALUES('', $1, $2, $3)`, sid.String(), subJSON, at); err != nil {
			t.Fatal(err)
		}
		revJSON, _ := json.Marshal(map[string]any{"revision": map[string]any{"id": rid, "status": status, "verdict": status, "verdictCode": status, "createdAt": at, "message": "diagnostic-must-not-leak", "reason": "private-reason-must-not-leak", "sourceSha256": "hash-must-not-leak", "cases": []any{map[string]any{"timeMs": 17, "message": "must-not-leak", "artifacts": map[string]any{"stdout": "secret"}}}, "compileOutput": map[string]any{"preview": "secret"}, "progress": map[string]any{"message": "secret"}}})
		if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.revisions(parent_id,id,data,updated_at) VALUES($1, $2, $3, $4)`, sid.String(), rid.String(), revJSON, at); err != nil {
			t.Fatal(err)
		}
		return sid
	}
	insert("ordinary", "cpp/17", "accepted", now.Add(-time.Minute))
	insert("contest", "python/3", "wrong_answer", now)
	insert("temporary", "go", "accepted", now.Add(time.Minute))

	read := func(token, path string, want int) map[string]json.RawMessage {
		t.Helper()
		response := doJSON(t, s, http.MethodGet, path, token, "")
		if response.Code != want {
			t.Fatalf("GET %s status=%d want=%d body=%s", path, response.Code, want, response.Body.String())
		}
		var envelope struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Data
	}
	if userData := read(userToken, "/admin/submissions", http.StatusForbidden); userData != nil {
		t.Fatal("non-admin unexpectedly received admin list")
	}
	read(userToken, "/submissions?scope=all&problemSlug="+url.QueryEscape(prefix), http.StatusForbidden)
	read(adminToken, "/submissions?scope=all", http.StatusBadRequest)
	allScope := read(adminToken, "/submissions?scope=all&problemSlug="+url.QueryEscape(prefix), http.StatusOK)
	var allItems []map[string]any
	if err := json.Unmarshal(allScope["items"], &allItems); err != nil {
		t.Fatal(err)
	}
	if len(allItems) != 1 || allItems[0]["id"] != ids[0].String() || allItems[0]["userId"] != user.String() {
		t.Fatalf("all-scope query did not return the linked private attempt exactly: %#v", allItems)
	}
	publicScope := read(adminToken, "/submissions?scope=public&problemSlug="+url.QueryEscape(prefix), http.StatusOK)
	var publicItems []map[string]any
	if err := json.Unmarshal(publicScope["items"], &publicItems); err != nil {
		t.Fatal(err)
	}
	if len(publicItems) != 0 {
		t.Fatalf("private attempt appeared in public scope: %#v", publicItems)
	}
	path := "/admin/submissions?q=" + url.QueryEscape(prefix) + "&page=1&pageSize=2"
	var page struct {
		Items    []map[string]any `json:"items"`
		Total    int              `json:"total"`
		Page     int              `json:"page"`
		PageSize int              `json:"pageSize"`
	}
	data := read(adminToken, path, http.StatusOK)
	if err := json.Unmarshal(data["items"], &page.Items); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(data["total"], &page.Total)
	if page.Total != 3 || len(page.Items) != 2 {
		t.Fatalf("page total/items=%d/%d", page.Total, len(page.Items))
	}
	if temporary, _ := page.Items[0]["temporary"].(bool); !temporary {
		t.Fatalf("first page should begin with newest temporary row: %v", page.Items[0]["temporary"])
	}
	current, ok := page.Items[0]["currentRevision"].(map[string]any)
	if !ok || current["maxTimeMs"] != float64(17) {
		t.Fatalf("derived maxTimeMs missing from metadata page: %#v", page.Items[0]["currentRevision"])
	}
	for _, item := range page.Items {
		if _, ok := item["source"]; ok {
			t.Fatal("list leaked source")
		}
		if _, ok := item["answers"]; ok {
			t.Fatal("list leaked answers")
		}
		row, _ := json.Marshal(item)
		for _, secret := range []string{"must-not-leak", "secret-answer", "secret", "diagnostic-must-not-leak", "private-reason-must-not-leak", "hash-must-not-leak"} {
			if string(row) != "" && strings.Contains(string(row), secret) {
				t.Fatalf("list leaked %q: %s", secret, row)
			}
		}
	}
	page2 := read(adminToken, "/admin/submissions?q="+url.QueryEscape(prefix)+"&page=2&pageSize=2", http.StatusOK)
	var rows2 []map[string]any
	if err := json.Unmarshal(page2["items"], &rows2); err != nil {
		t.Fatal(err)
	}
	if len(rows2) != 1 {
		t.Fatalf("second page has %d rows, want 1", len(rows2))
	}
	if temporary, _ := rows2[0]["temporary"].(bool); temporary {
		t.Fatal("stable page 2 repeated the newest temporary row")
	}
	filtered := read(adminToken, "/admin/submissions?q="+url.QueryEscape(prefix)+"&user="+user.String()+"&status=accepted&language=go&page=1&pageSize=100", http.StatusOK)
	var filteredItems []map[string]any
	if err := json.Unmarshal(filtered["items"], &filteredItems); err != nil {
		t.Fatal(err)
	}
	if len(filteredItems) != 1 {
		t.Fatalf("combined filters returned %d rows, want 1", len(filteredItems))
	}
	if got, _ := filteredItems[0]["temporary"].(bool); !got {
		t.Fatalf("filtered row should be temporary, got %v", filteredItems[0]["temporary"])
	}
	dateFiltered := read(adminToken, "/admin/submissions?q="+url.QueryEscape(prefix)+"&createdFrom="+url.QueryEscape(now.Format(time.RFC3339Nano))+"&createdBefore="+url.QueryEscape(now.Add(time.Second).Format(time.RFC3339Nano))+"&status=wrong_answer&language=python%2F3", http.StatusOK)
	var dateItems []map[string]any
	if err := json.Unmarshal(dateFiltered["items"], &dateItems); err != nil {
		t.Fatal(err)
	}
	if len(dateItems) != 1 || dateItems[0]["language"] != "python/3" || dateItems[0]["contestId"] == nil {
		t.Fatalf("date/status/language filters did not select only the contest row: %#v", dateItems)
	}
	revision, ok := dateItems[0]["currentRevision"].(map[string]any)
	if !ok || revision["verdictCode"] != "wrong_answer" {
		t.Fatalf("status filter result revision=%#v", dateItems[0]["currentRevision"])
	}
}
