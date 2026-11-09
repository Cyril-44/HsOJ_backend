package assetref

import "testing"

func TestIsURLOrImageReference(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true},
		{"https://cdn.example.org/avatar.png", true},
		{"http://example.org/a", true},
		{"/files/550e8400-e29b-41d4-a716-446655440000/raw", true},
		{"/files/550E8400-E29B-41D4-A716-446655440000/raw", false},
		{"/files/550e8400-e29b-41d4-a716-446655440000/raw?x=1", false},
		{"/files/550e8400-e29b-41d4-a716-446655440000/raw#x", false},
		{"/files/../550e8400-e29b-41d4-a716-446655440000/raw", false},
		{"//example.org/avatar.png", false},
		{"ftp://example.org/avatar.png", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			if got := IsURLOrImageReference(tc.value); got != tc.want {
				t.Fatalf("IsURLOrImageReference(%q) = %t, want %t", tc.value, got, tc.want)
			}
		})
	}
}
