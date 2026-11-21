package api

import (
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
)

func TestSQLFavoritesPersistenceAndPagination(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "favorites-fixture-a", JWTRefreshSecret: "favorites-fixture-r"})
	closeFixture(t, s)
	owner, token := fixUser(t, s, uuid.NewString()+"@example.test")
	_, otherToken := fixUser(t, s, uuid.NewString()+"@example.test")
	req := func(method, path, credential, body string, want int) map[string]json.RawMessage {
		t.Helper()
		response := doJSON(t, s, method, path, credential, body)
		if response.Code != want {
			t.Fatalf("%s %s: got %d wanted %d: %s", method, path, response.Code, want, response.Body.String())
		}
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		var errBody json.RawMessage
		hasError := json.Unmarshal(envelope["error"], &errBody) == nil && len(errBody) > 0 && string(errBody) != "null"
		if want < 200 || want >= 300 {
			if !hasError {
				t.Fatalf("expected API error response: %s", response.Body.String())
			}
			return map[string]json.RawMessage{}
		}
		if hasError {
			t.Fatalf("unexpected API error: %s", errBody)
		}
		var data map[string]json.RawMessage
		if err := json.Unmarshal(envelope["data"], &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	first := `{"path":"/problems/z?b=2&a=1#overview","title":" Zebra ","category":"problem","saved":true}`
	req("PUT", "/personal/favorites", token, `{"path":"/problems/z","title":"Zebra","category":"problem"}`, 400)
	data := req("PUT", "/personal/favorites", token, first, 200)
	var saved bool
	if err := json.Unmarshal(data["saved"], &saved); err != nil || !saved {
		t.Fatalf("favorite write saved state: %s", data["saved"])
	}
	var item struct {
		Path     string    `json:"path"`
		Title    string    `json:"title"`
		Category string    `json:"category"`
		SavedAt  time.Time `json:"savedAt"`
	}
	if err := json.Unmarshal(data["item"], &item); err != nil {
		t.Fatal(err)
	}
	if item.Path != "/problems/z?a=1&b=2#overview" || item.Title != "Zebra" {
		t.Fatalf("favorite write: %+v", item)
	}
	originalSavedAt := item.SavedAt
	// Duplicate save is idempotent and does not reset the saved timestamp.
	data = req("PUT", "/personal/favorites", token, first, 200)
	if err := json.Unmarshal(data["item"], &item); err != nil || !item.SavedAt.Equal(originalSavedAt) {
		t.Fatalf("duplicate save changed savedAt: %+v %v", item, err)
	}
	second := `{"path":"/blogs/a","title":"Alpha","category":"blog","saved":true}`
	req("PUT", "/personal/favorites", token, second, 200)
	page := req("GET", "/personal/favorites?sort=title&order=asc&page=1&pageSize=1", token, "", 200)
	var list struct {
		Items []struct {
			Path  string `json:"path"`
			Title string `json:"title"`
		} `json:"items"`
		Total, Page, PageSize int
	}
	if err := json.Unmarshal(page["items"], &list.Items); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(page["total"], &list.Total); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Title != "Alpha" || list.Total != 2 {
		t.Fatalf("server title pagination: %+v total=%d", list.Items, list.Total)
	}
	filtered := req("GET", "/personal/favorites?q=%20ZEB%20&page=1&pageSize=1", token, "", 200)
	if err := json.Unmarshal(filtered["items"], &list.Items); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(filtered["total"], &list.Total); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Title != "Zebra" || list.Total != 1 {
		t.Fatalf("case-insensitive favorite search: %+v total=%d", list.Items, list.Total)
	}
	filtered = req("GET", "/personal/favorites?q=%2Fblogs%2F&page=1&pageSize=1", token, "", 200)
	if err := json.Unmarshal(filtered["total"], &list.Total); err != nil || list.Total != 1 {
		t.Fatalf("favorite path search total: %d %v", list.Total, err)
	}
	tooLong := strings.Repeat("a", 201)
	req("GET", "/personal/favorites?q="+url.QueryEscape(tooLong), token, "", 400)
	foreign := req("GET", "/personal/favorites", otherToken, "", 200)
	var foreignItems []json.RawMessage
	if err := json.Unmarshal(foreign["items"], &foreignItems); err != nil || len(foreignItems) != 0 {
		t.Fatalf("another user saw favorites: %s", foreign["items"])
	}
	status := req("GET", "/personal/favorites/status?path=%2Fproblems%2Fz%3Fb%3D2%26a%3D1%23overview", otherToken, "", 200)
	var statusBody struct {
		Saved bool `json:"saved"`
	}
	if err := json.Unmarshal(status["saved"], &statusBody.Saved); err != nil || statusBody.Saved {
		t.Fatalf("foreign status exposed favorite: %s", status["saved"])
	}
	status = req("GET", "/personal/favorites/status?path=%2Fproblems%2Fz%3Fa%3D1%26b%3D2%23overview", token, "", 200)
	if err := json.Unmarshal(status["saved"], &statusBody.Saved); err != nil || !statusBody.Saved {
		t.Fatalf("owner status: %s", status["saved"])
	}
	unsave := `{"path":"/problems/z?b=2&a=1#overview","title":"changed metadata ignored","category":"other","saved":false}`
	req("PUT", "/personal/favorites", token, unsave, 200)
	req("PUT", "/personal/favorites", token, unsave, 200)
	var currentTitle string
	if err := s.stateStore.DB.QueryRow(`SELECT title FROM community.favorites WHERE owner_id=$1 AND path=$2`, owner, "/problems/z?a=1&b=2#overview").Scan(&currentTitle); err != nil || currentTitle != "Zebra" {
		t.Fatalf("duplicate removal changed metadata: %q %v", currentTitle, err)
	}
	var revisions int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM community.favorite_revisions WHERE owner_id=$1 AND path=$2`, owner, "/problems/z?a=1&b=2#overview").Scan(&revisions); err != nil || revisions != 2 {
		t.Fatalf("favorite history after hide: %d %v", revisions, err)
	}
	restored := `{"path":"/problems/z?a=1&b=2#overview","title":"Restored zebra","category":"problem","saved":true}`
	req("PUT", "/personal/favorites", token, restored, 200)
	var restoredAt time.Time
	if err := s.stateStore.DB.QueryRow(`SELECT saved_at FROM community.favorites WHERE owner_id=$1 AND path=$2`, owner, "/problems/z?a=1&b=2#overview").Scan(&restoredAt); err != nil || !restoredAt.After(originalSavedAt) {
		t.Fatalf("restore did not start a new saved period: %v %v", restoredAt, err)
	}
	if _, err := s.stateStore.DB.Exec(`UPDATE community.favorite_revisions SET title='mutated' WHERE owner_id=$1 AND path=$2`, owner, "/problems/z?a=1&b=2#overview"); err == nil {
		t.Fatal("favorite history was mutable")
	}
	if _, err := s.stateStore.DB.Exec(`DELETE FROM community.favorites WHERE owner_id=$1`, owner); err == nil {
		t.Fatal("favorite rows could be physically deleted")
	}
}
