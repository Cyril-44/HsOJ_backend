package api

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/storage"
)

func seedJudgeResultArtifact(t *testing.T, s *Server, owner uuid.UUID, slug string, jobID string, runID string, attempt int, caseID, kind, content string) *judge.ArtifactRef {
	t.Helper()
	digest := sha256.Sum256([]byte(content))
	ref := &judge.ArtifactRef{ID: uuid.NewString(), Bytes: int64(len(content)), SHA256: hex.EncodeToString(digest[:])}
	scope := storage.JudgeArtifactScope{JobID: jobID, RunID: runID, Attempt: attempt, CaseID: caseID, Kind: kind, SHA256: ref.SHA256}
	if err := s.storageService.SeedJudgeArtifactFixture(uuid.MustParse(ref.ID), owner, slug, scope, []byte(content)); err != nil {
		t.Fatalf("seed %s result artifact: %v", kind, err)
	}
	return ref
}
