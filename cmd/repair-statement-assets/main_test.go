package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRewriteOnlyStatementMarkdown(t *testing.T) {
	input := []byte(`{"branches":[{"branch":"Default","statementMode":"custom","sections":[{"type":"markdown","markdown":"![x](/files/00000000-0000-0000-0000-000000000001/raw)"},{"type":"sample","sample":{"input":"/files/00000000-0000-0000-0000-000000000002/raw","explanation":"see ](/files/00000000-0000-0000-0000-000000000003/raw)"}}],"inputSpec":"see ](/files/00000000-0000-0000-0000-000000000004/raw)"}],"typeConfig":{"markdown":"/files/00000000-0000-0000-0000-000000000005/raw"},"largeNumber":900719925474099312345}`)
	got, refs, err := rewrite(input)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, ref := range refs {
		ids[ref.id.String()] = true
	}
	if len(refs) != 2 || !ids["00000000-0000-0000-0000-000000000001"] || !ids["00000000-0000-0000-0000-000000000003"] {
		t.Fatalf("refs = %#v", refs)
	}
	var doc map[string]any
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	branches := doc["branches"].([]any)
	sections := branches[0].(map[string]any)["sections"].([]any)
	if sections[0].(map[string]any)["markdown"] != "![x](/assets/00000000-0000-0000-0000-000000000001)" {
		t.Fatalf("markdown not rewritten: %s", got)
	}
	if !json.Valid(got) || string(got) == "" || !contains(string(got), `900719925474099312345`) {
		t.Fatalf("JSON number precision changed: %s", got)
	}
	if !contains(string(got), `/files/00000000-0000-0000-0000-000000000002/raw`) ||
		!contains(string(got), `/files/00000000-0000-0000-0000-000000000004/raw`) ||
		!contains(string(got), `/files/00000000-0000-0000-0000-000000000005/raw`) {
		t.Fatalf("non-rendered fields changed: %s", got)
	}
}

func contains(s, substr string) bool { return strings.Contains(s, substr) }

func TestRewriteIdempotent(t *testing.T) {
	input := []byte(`{"branches":[{"statement":"![x](/assets/00000000-0000-0000-0000-000000000001)"}]}`)
	got, refs, err := rewrite(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 0 || string(got) != string(input) {
		t.Fatalf("rewrite changed canonical statement: refs=%v got=%s", refs, got)
	}
}
