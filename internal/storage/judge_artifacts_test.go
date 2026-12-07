package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"testing"

	"github.com/google/uuid"
)

func TestJudgeArtifactsAreRegisteredPrivately(t *testing.T) {
	s, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner, id := uuid.New(), uuid.New()
	content := []byte("artifact fixture")
	digest := fmt.Sprintf("%x", sha256.Sum256(content))
	scope := JudgeArtifactScope{JobID: uuid.NewString(), RunID: uuid.NewString(), Attempt: 2, CaseID: "case-1", Kind: "output", SHA256: digest}
	if err := s.SeedJudgeArtifactFixture(id, owner, "p1", scope, content); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AuthorizeDownload(owner, id.String()); err != ErrForbidden {
		t.Fatalf("generic download accepted judge artifact: %v", err)
	}
	got, err := s.ReadJudgeArtifact(context.Background(), id, owner, "p1", scope, 1024)
	if err != nil || string(got) != string(content) {
		t.Fatalf("bounded fixture read: %q %v", got, err)
	}
	largeID := uuid.New()
	largeContent := bytes.Repeat([]byte("a large artifact prefix\n"), 300)
	largeScope := scope
	largeScope.RunID = uuid.NewString()
	largeScope.CaseID = "case-large"
	largeScope.SHA256 = fmt.Sprintf("%x", sha256.Sum256(largeContent))
	if err := s.SeedJudgeArtifactFixture(largeID, owner, "p1", largeScope, largeContent); err != nil {
		t.Fatal(err)
	}
	prefix, err := s.ReadJudgeArtifact(context.Background(), largeID, owner, "p1", largeScope, 16)
	if err != nil || len(prefix) != 16 || !bytes.Equal(prefix, largeContent[:16]) {
		t.Fatalf("large prefix: %d bytes, %v", len(prefix), err)
	}
	complete, err := s.ReadJudgeArtifact(context.Background(), largeID, owner, "p1", largeScope, int64(len(largeContent)))
	if err != nil || !bytes.Equal(complete, largeContent) {
		t.Fatalf("full object read/checksum: %d bytes, %v", len(complete), err)
	}
	if _, err := s.ReadJudgeArtifact(context.Background(), id, owner, "p1", JudgeArtifactScope{JobID: scope.JobID, RunID: scope.RunID, Attempt: 2, CaseID: "CASE-1", Kind: "output", SHA256: digest}, 1024); err == nil {
		t.Fatal("case scope comparison must be case sensitive")
	}
	if _, err := s.PrepareJudgeArtifact(context.Background(), uuid.Nil, owner, "p1", int64(len(content)), scope); err != ErrInvalid {
		t.Fatalf("nil UUID accepted: %v", err)
	}
	bad := scope
	bad.Attempt = 0
	if _, err := s.PrepareJudgeArtifact(context.Background(), uuid.New(), owner, "p1", int64(len(content)), bad); err != ErrInvalid {
		t.Fatalf("invalid scope accepted: %v", err)
	}
	compile := scope
	compile.CaseID = ""
	compile.Kind = "compileOutput"
	if _, err := s.PrepareJudgeArtifact(context.Background(), uuid.New(), owner, "p1", int64(len(content)), compile); err != nil {
		t.Fatalf("compile output may omit case ID: %v", err)
	}
	compile.Kind = "output"
	if _, err := s.PrepareJudgeArtifact(context.Background(), uuid.New(), owner, "p1", int64(len(content)), compile); err != ErrInvalid {
		t.Fatalf("case artifact omitted case ID: %v", err)
	}
	opened, err := s.OpenRecord(context.Background(), FileRecord{ObjectKey: id.String(), Category: JudgeArtifact, Size: int64(len(content)), content: string(content)}, 2, 6)
	if err != nil {
		t.Fatal(err)
	}
	ranged, err := io.ReadAll(opened)
	_ = opened.Close()
	if err != nil || string(ranged) != "tifac" {
		t.Fatalf("range read: %q %v", ranged, err)
	}
}

func TestJudgeArtifactMinIOIdentityConfiguration(t *testing.T) {
	if _, err := NewWithJudgeArtifactStorage("", "", "", "main", "artifacts", "only-access", "", false, nil); err == nil {
		t.Fatal("partial judge artifact credentials accepted")
	}
	if _, err := NewWithJudgeArtifactStorage("", "", "", "same", "same", "", "", false, nil); err == nil {
		t.Fatal("shared bucket accepted")
	}
	endpoint := s3Fixture(t)
	service, err := NewWithJudgeArtifactStorage(endpoint, "fixture-access", "fixture-secret", "main-"+uuid.NewString(), "artifacts-"+uuid.NewString(), "read-access", "read-secret", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if service.client == nil || service.artifactClient == nil || service.client == service.artifactClient {
		t.Fatal("dedicated artifact credentials did not create a separate client")
	}
}
