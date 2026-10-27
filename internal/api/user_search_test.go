package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

// Global user search (GET /users/search): login-gated site-wide lookup for
// permission pickers.  Display names match as substrings; an email matches
// only as the whole query, and only exact-email hits echo the address —
// the directory cannot be enumerated by partial addresses.
func TestGlobalUserSearch(t *testing.T) {
	s := New(config.Config{JWTAccessSecret: "a", JWTRefreshSecret: "r", AccessTokenTTL: time.Hour, RefreshTokenTTL: time.Hour})
	// Deterministic display names; emails chosen so no cross-matches occur.
	fixUser(t, s, "alice-search@hsoj.local") // display name "Fixer"
	bobUser, _, _ := s.auth.Register("bob-target@hsoj.local", "password1234", "Bob Target")
	_, _, _ = s.auth.Register("carol@hsoj.local", "password1234", "Carol Bobson")
	_, token := fixUser(t, s, "searcher@hsoj.local")

	search := func(query string, auth bool) (int, []map[string]any) {
		t.Helper()
		r := httptest.NewRequest("GET", query, nil)
		if auth {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()

		s.Router().ServeHTTP(w, r)
		var body struct {
			Data struct {
				Items []map[string]any `json:"items"`
			} `json:"data"`
		}
		if w.Code == 200 {
			if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
				t.Fatalf("decode: %v", err)
			}
		}
		return w.Code, body.Data.Items
	}

	// Anonymous callers are rejected (the directory itself is login-only).
	if code, _ := search("/users/search?q=Bob", false); code != 401 {
		t.Fatalf("anonymous search: %d", code)
	}

	// Display-name substring finds both Bobs; no emails leak.  (Both
	// register within the same clock tick, so intra-rank order is the id
	// tie-break — assert membership, not the exact sequence.)
	code, items := search("/users/search?q=bob", true)
	if code != 200 || len(items) != 2 {
		t.Fatalf("name substring: code=%d items=%v", code, items)
	}
	names := map[string]bool{items[0]["displayName"].(string): true, items[1]["displayName"].(string): true}
	if !names["Carol Bobson"] || !names["Bob Target"] {
		t.Fatalf("name matches: %v", items)
	}
	for _, item := range items {
		if _, ok := item["email"]; ok {
			t.Fatalf("display-name hit must not carry an email: %v", item)
		}
	}

	// Prefix beats substring: both prefix hits come before the substring
	// hit, prefix hits ordered by registration time desc (newest first).
	_, _, _ = s.auth.Register("zoe-prefix@hsoj.local", "password1234", "Bobble Newest")
	_, items = search("/users/search?q=bob", true)
	if len(items) != 3 || items[0]["displayName"] != "Bobble Newest" ||
		items[1]["displayName"] != "Bob Target" || items[2]["displayName"] != "Carol Bobson" {
		t.Fatalf("prefix ranking: %v", items)
	}

	// Exact email: the hit ranks first and carries the address.
	code, items = search("/users/search?q=bob-target@hsoj.local", true)
	if code != 200 || len(items) != 1 || items[0]["id"] != bobUser.ID.String() ||
		items[0]["email"] != "bob-target@hsoj.local" {
		t.Fatalf("exact email: code=%d items=%v", code, items)
	}

	// Partial email must not enumerate: substring of an address is neither
	// a display-name substring nor the exact address.
	_, items = search("/users/search?q=bob-target@hsoj", true)
	if len(items) != 0 {
		t.Fatalf("partial email must not match: %v", items)
	}

	// limit clamps the dropdown; invalid values 400.
	_, items = search("/users/search?q=Bob&limit=1", true)
	if len(items) != 1 {
		t.Fatalf("limit: %v", items)
	}
	if code, _ := search("/users/search?q=Bob&limit=21", true); code != 400 {
		t.Fatalf("limit range: %d", code)
	}
	if code, _ := search("/users/search?q="+strings.Repeat("x", 129), true); code != 400 {
		t.Fatalf("q length: %d", code)
	}
	// Case-insensitive email matching.
	code, items = search("/users/search?q=BOB-TARGET@hsoj.local", true)
	if code != 200 || len(items) != 1 {
		t.Fatalf("email case-insensitivity: %v", items)
	}
}
