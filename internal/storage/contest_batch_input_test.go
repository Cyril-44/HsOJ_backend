package storage

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestContestBatchInputIsPrivateAndOwnerScoped(t *testing.T) {
	s, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner, other := uuid.New(), uuid.New()
	input := `{"items":[1,2]}`
	id, err := s.StoreContestBatchInput(context.Background(), owner, "application/json", strings.NewReader(input), int64(len(input)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.OpenContestBatchInput(context.Background(), owner, id)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(got)
	_ = got.Close()
	if err != nil || string(data) != input {
		t.Fatalf("read staged input: %q, %v", data, err)
	}
	if _, err := s.OpenContestBatchInput(context.Background(), other, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign owner access: %v", err)
	}
	if _, err := s.AuthorizeDownload(owner, id.String()); !errors.Is(err, ErrForbidden) {
		t.Fatalf("generic download allowed private input: %v", err)
	}
	if _, _, _, err := s.Preview(context.Background(), id.String()); !errors.Is(err, ErrForbidden) {
		t.Fatalf("generic preview exposed private input: %v", err)
	}
}

func TestContestBatchInputRejectsOversizeAndSizeMismatch(t *testing.T) {
	s, _ := New("", "", "", "", false, nil)
	s.SetMaxContestBatchInputBytes(1024)
	owner := uuid.New()
	if _, err := s.StoreContestBatchInput(context.Background(), owner, "application/json", strings.NewReader("abc"), 2); !errors.Is(err, ErrInvalid) {
		t.Fatalf("mismatched size accepted: %v", err)
	}
	if _, err := s.StoreContestBatchInput(context.Background(), owner, "application/json", strings.NewReader(strings.Repeat("x", 1025)), -1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversize input accepted: %v", err)
	}
	if _, err := s.StoreContestBatchInput(context.Background(), owner, "application/json\r\nX-Evil: yes", strings.NewReader("{}"), 2); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unsafe content type accepted: %v", err)
	}
	id, err := s.StoreContestBatchInput(context.Background(), owner, "application/json", strings.NewReader(strings.Repeat("x", 1024)), 1024)
	if err != nil {
		t.Fatalf("within custom limit failed: %v", err)
	}
	s.SetMaxContestBatchInputBytes(512)
	if _, err := s.OpenContestBatchInput(context.Background(), owner, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open should enforce lowered custom limit, got %v", err)
	}
}
