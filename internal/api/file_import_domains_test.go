package api

import (
	"reflect"
	"testing"
)

func TestNormalizeImportDomains(t *testing.T) {
	got, err := normalizeImportDomains([]string{" Pixeldrain.COM. ", "cdn.example.org", "pixeldrain.com"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"cdn.example.org", "pixeldrain.com"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizeImportDomains()=%v, want %v", got, want)
	}
	if got, err = normalizeImportDomains([]string{}); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty domain set must remain empty: %#v, %v", got, err)
	}
}

func TestNormalizeImportDomainRejectsUnsafeHostForms(t *testing.T) {
	for _, value := range []string{
		"https://example.org", "*.example.org", "example.org/path", "example.org:443",
		"user@example.org", "localhost", "a.localhost", "host.local", "127.0.0.1",
		"foo.123", "-bad.example.org", "bad-.example.org", "not a domain",
	} {
		if got, err := normalizeImportDomain(value); err == nil {
			t.Errorf("normalizeImportDomain(%q)=%q, want error", value, got)
		}
	}
}
