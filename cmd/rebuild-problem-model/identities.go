package main

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// Historical imports may predate a recreated account UUID. An immutable,
// checksum-verified user archive can establish an exact unique-email identity
// match. No account, password, role or session is imported from this archive.
func readIdentityAliases(folder string, model *legacyModel, result *report) error {
	if folder == "" {
		return nil
	}
	manifest, err := os.ReadFile(filepath.Join(folder, "SHA256SUMS"))
	if err != nil {
		return fmt.Errorf("identity archive checksum manifest unavailable")
	}
	expected := map[string]string{}
	for _, line := range strings.Split(string(manifest), "\n") {
		parts := strings.Fields(line)
		if len(parts) == 2 {
			expected[filepath.Clean(strings.TrimPrefix(parts[1], "*"))] = parts[0]
		}
	}
	verify := func(name string) error {
		hash, ok := expected[name]
		if !ok {
			return fmt.Errorf("identity archive checksum missing for %s", name)
		}
		file, err := os.Open(filepath.Join(folder, name))
		if err != nil {
			return fmt.Errorf("identity archive file unavailable: %s", name)
		}
		defer file.Close()
		sum := sha256.New()
		if _, err := io.Copy(sum, file); err != nil {
			return err
		}
		if hex.EncodeToString(sum.Sum(nil)) != hash {
			return fmt.Errorf("identity archive checksum differs for %s", name)
		}
		return nil
	}
	for _, name := range []string{"users.columns", "users.tsv.gz"} {
		if err := verify(name); err != nil {
			return err
		}
	}
	columns, err := os.ReadFile(filepath.Join(folder, "users.columns"))
	if err != nil {
		return err
	}
	idColumn, emailColumn := -1, -1
	for i, column := range strings.Split(strings.TrimSpace(string(columns)), ",") {
		if column == "id" {
			idColumn = i
		}
		if column == "email" {
			emailColumn = i
		}
	}
	if idColumn != 0 || emailColumn != 1 {
		return fmt.Errorf("identity archive user columns invalid")
	}
	current := map[string]uuid.UUID{}
	for id, account := range model.Users {
		email := strings.ToLower(strings.TrimSpace(account.Email))
		if _, exists := current[email]; exists {
			return fmt.Errorf("source has ambiguous account emails")
		}
		current[email] = id
	}
	file, err := os.Open(filepath.Join(folder, "users.tsv.gz"))
	if err != nil {
		return err
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer reader.Close()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), "\t")
		if idColumn >= len(fields) || emailColumn >= len(fields) {
			return fmt.Errorf("identity archive row malformed")
		}
		old, err := uuid.Parse(fields[idColumn])
		if err != nil {
			return fmt.Errorf("identity archive UUID malformed")
		}
		if _, exists := model.Users[old]; exists {
			continue
		}
		email := strings.ToLower(strings.TrimSpace(fields[emailColumn]))
		matched, exists := current[email]
		if !exists {
			continue
		}
		if previous, ok := model.Aliases[old]; ok && previous != matched {
			return fmt.Errorf("identity archive has ambiguous historical UUID")
		}
		model.Aliases[old] = matched
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("identity archive cannot be read")
	}
	result.IdentityAliases = map[string]string{}
	for old, current := range model.Aliases {
		result.IdentityAliases[old.String()] = current.String()
	}
	return nil
}
func (model *legacyModel) actor(id uuid.UUID) uuid.UUID {
	if mapped, ok := model.Aliases[id]; ok {
		return mapped
	}
	return id
}
