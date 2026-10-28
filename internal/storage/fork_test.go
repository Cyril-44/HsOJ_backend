package storage

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestForkUsesIndependentUUIDsAndCompleteServerCopiedBytes(t *testing.T) {
	s, err := New(s3Fixture(t), "fixture", "fixture", "fixture-bucket", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	actor := uuid.New()
	raw := strings.Repeat("hello\x00", 1000)
	original, err := s.PutNamed(context.Background(), TestData, actor, "source", "data.in", raw, "application/octet-stream")
	if err != nil {
		t.Fatal(err)
	}
	copied, err := s.ClonePinned(context.Background(), original.ID, uuid.New(), TestData, "fork", "data.in")
	if err != nil {
		t.Fatal(err)
	}
	if copied.ID == original.ID || copied.ObjectKey != copied.ID || copied.Checksum != original.Checksum || copied.Size != original.Size || copied.ProblemSlug != "fork" {
		t.Fatal("incorrect clone binding")
	}
	content, err := s.Get(context.Background(), copied.ID)
	if err != nil || content != raw {
		t.Fatal("full object bytes were not copied", err)
	}
}
