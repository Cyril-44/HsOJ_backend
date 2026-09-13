package storage

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func TestRestoreVersionFallback(t *testing.T) {
	s, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	node, err := s.Upload(context.Background(), owner, "a.md", "text/markdown", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewVersion(context.Background(), owner, node.ID, "text/markdown", "v2"); err != nil {
		t.Fatalf("v2: %v", err)
	}
	versions, err := s.Versions(owner, uuid.MustParse(node.ID))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("versions: %+v", versions)
	restored, err := s.RestoreVersion(context.Background(), owner, uuid.MustParse(node.ID), 1)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Logf("restored: %+v", restored)
}
