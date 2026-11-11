package social

import "testing"

func TestCanonicalFavoritePath(t *testing.T) {
	tests := []struct {
		name, input, want string
		ok                bool
	}{
		{"plain route", "/problems/a", "/problems/a", true},
		{"sorted query and hash", "/problems/a?z=2&a=1#sample", "/problems/a?a=1&z=2#sample", true},
		{"absolute URL", "https://example.test/problems/a", "", false},
		{"protocol relative", "//example.test/a", "", false},
		{"encoded protocol relative", "/%2f/example.test/a", "", false},
		{"backslash", "/problems\\a", "", false},
		{"encoded backslash", "/problems/%5ca", "", false},
		{"dot segment", "/problems/../file-shares/token", "", false},
		{"encoded dot segment", "/problems/%2e%2e/file-shares/token", "", false},
		{"file capability", "/file-shares/secret", "", false},
		{"encoded team capability", "/team-%69nvitations/secret", "", false},
		{"team contest invitation capability", "/team/123/contest-invitations/secret", "", false},
		{"contest capability", "/contest-invitations/secret", "", false},
		{"temporary fork capability", "/submissions/temporary/new?fork=uuid", "", false},
		{"ordinary temporary submission page", "/submissions/temporary/new", "/submissions/temporary/new", true},
		{"embedded redirect", "/problems/a?redirect=%2Fcontest-invitations%2Fsecret", "", false},
		{"access token query", "/problems/a?access_token=secret", "", false},
		{"password query", "/problems/a?myPassword=secret", "", false},
		{"oauth fragment", "/problems/a#access_token=secret", "", false},
		{"hash route oauth fragment", "/problems/a#/route?access_token=secret", "", false},
		{"ordinary code anchor", "/problems/a#code", "/problems/a#code", true},
		{"percent fragment", "/home#a%25b", "/home#a%25b", true},
		{"percent stable fragment", "/home#a%252520b", "/home#a%252520b", true},
		{"control query", "/problems/a?x=%0a", "", false},
		{"control fragment", "/problems/a#x%7f", "", false},
		{"bad query escape", "/problems/a?x=%zz", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CanonicalFavoritePath(tc.input)
			if (err == nil) != tc.ok || got != tc.want {
				t.Fatalf("CanonicalFavoritePath(%q)=(%q,%v), want (%q, ok=%t)", tc.input, got, err, tc.want, tc.ok)
			}
			if tc.ok {
				canonical, err := CanonicalFavoritePath(got)
				if err != nil || canonical != got {
					t.Fatalf("canonical path is not stable: %q -> %q (%v)", got, canonical, err)
				}
			}
		})
	}
}

func TestValidateFavoriteInput(t *testing.T) {
	for _, in := range []FavoriteInput{
		{Path: "/a", Title: " ", Category: "other", Saved: true},
		{Path: "/a", Title: "A", Category: "unknown", Saved: true},
		{Path: "/a", Title: "A", Category: "problem", Saved: true},
	} {
		_, err := ValidateFavoriteInput(in)
		valid := in.Title == "A" && in.Category == "problem"
		if (err == nil) != valid {
			t.Fatalf("validation for %+v returned %v", in, err)
		}
	}
}
