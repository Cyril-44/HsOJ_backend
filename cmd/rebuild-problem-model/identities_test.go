package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestHistoricalIdentityRequiresVerifiedUniqueEmail(t *testing.T) {
	old, current := uuid.New(), uuid.New()
	directory := t.TempDir()
	columns := []byte("id,email,role,password_hash\n")
	var encoded bytes.Buffer
	zip := gzip.NewWriter(&encoded)
	fmt.Fprintf(zip, "%s\towner@example.test\tadmin\tNEVER_IMPORT\n", old)
	if err := zip.Close(); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{"users.columns": columns, "users.tsv.gz": encoded.Bytes()} {
		if err := os.WriteFile(filepath.Join(directory, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	manifest := fmt.Sprintf("%x  ./users.columns\n%x  ./users.tsv.gz\n", sha256.Sum256(columns), sha256.Sum256(encoded.Bytes()))
	if err := os.WriteFile(filepath.Join(directory, "SHA256SUMS"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	model := &legacyModel{Users: map[uuid.UUID]legacyAccount{current: {ID: current, Email: "owner@example.test"}}, Aliases: map[uuid.UUID]uuid.UUID{}}
	result := &report{}
	if err := readIdentityAliases(directory, model, result); err != nil {
		t.Fatal(err)
	}
	if model.actor(old) != current || len(model.Users) != 1 || result.IdentityAliases[old.String()] != current.String() {
		t.Fatal("verified identity was not mapped or a source account was imported")
	}
	if err := os.WriteFile(filepath.Join(directory, "users.tsv.gz"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := readIdentityAliases(directory, model, &report{}); err == nil {
		t.Fatal("tampered identity archive accepted")
	}
}
