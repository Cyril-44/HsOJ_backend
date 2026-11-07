package api

import (
	"net/url"
	"testing"
)

func TestParseDirectoryDates(t *testing.T) {
	values := url.Values{"createdFrom": {"2026-01-01T00:00:00Z"}, "createdBefore": {"2026-01-02T00:00:00+00:00"}}
	from, before, err := parseDirectoryDates(values)
	if err != nil || from == nil || before == nil || !from.Before(*before) {
		t.Fatalf("valid bounds: %v %v %v", from, before, err)
	}
	for _, bad := range []url.Values{
		{"createdFrom": {"yesterday"}},
		{"createdFrom": {"2026-01-02T00:00:00Z"}, "createdBefore": {"2026-01-02T00:00:00Z"}},
		{"createdFrom": {"2026-01-03T00:00:00Z"}, "createdBefore": {"2026-01-02T00:00:00Z"}},
	} {
		if _, _, err := parseDirectoryDates(bad); err == nil {
			t.Fatalf("accepted invalid bounds: %v", bad)
		}
	}
}
