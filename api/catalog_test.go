package api

import "testing"

func TestEmbeddedCatalogParsesAndMatches(t *testing.T) {
	if err := Validate(); err != nil {
		t.Fatal(err)
	}
	ops := Catalog()
	if len(ops) == 0 {
		t.Fatal("empty operation catalog")
	}
	seen := map[string]bool{}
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
	}
}
