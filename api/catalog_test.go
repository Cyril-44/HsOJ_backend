package api

import (
	"net/http"
	"testing"
)

func TestEmbeddedCatalogParsesAndMatches(t *testing.T) {
	if err := Validate(); err != nil {
		t.Fatal(err)
	}
	ops := Catalog()
	if len(ops) == 0 {
		t.Fatal("empty operation catalog")
	}
	if _, ok := Match(http.MethodGet, "/ws"); ok {
		t.Fatal("/ws must be removed from the operation catalog")
	}
	seen := map[string]bool{}
	exemptCount := 0
	for _, op := range ops {
		key := op.Method + " " + op.Path
		if seen[key] {
			t.Fatalf("duplicate catalog entry %s", key)
		}
		seen[key] = true
		matched, ok := Match(op.Method, op.Path)
		if !ok || matched.OperationID != op.OperationID {
			t.Fatalf("Match(%q, %q) = %#v, %v", op.Method, op.Path, matched, ok)
		}
		if IsSystemRecaptchaExempt(op.Method, op.Path) {
			exemptCount++
			if op.Captcha != nil {
				t.Fatalf("system-exempt operation %s must not have captcha metadata", key)
			}
			continue
		}
		if op.Captcha == nil {
			t.Fatalf("configurable operation %s missing captcha metadata", key)
		}
		wantVersion := 3
		if op.Method == http.MethodPost && (op.Path == "/auth/login" || op.Path == "/auth/register") {
			wantVersion = 2
		}
		if op.Captcha.Version != wantVersion {
			t.Fatalf("operation %s captcha version = %d, want %d", key, op.Captcha.Version, wantVersion)
		}
		if op.Captcha.Action == "" {
			t.Fatalf("operation %s has empty captcha action", key)
		}
	}
	if exemptCount != len(systemRecaptchaExempt) {
		t.Fatalf("system-exempt count = %d, want %d", exemptCount, len(systemRecaptchaExempt))
	}
	rawFile, ok := Match(http.MethodGet, "/personal/files/{id}/raw")
	if !ok || rawFile.Captcha == nil || rawFile.Captcha.Action != "file_read" || rawFile.Captcha.Version != 3 {
		t.Fatalf("raw file operation policy = %+v", rawFile)
	}
}
