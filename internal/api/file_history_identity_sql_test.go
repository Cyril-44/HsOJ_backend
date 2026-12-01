package api

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func TestSQLUnifiedTestdataHistoryAndRestoreStayWithProblemIdentity(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "file-history-access", JWTRefreshSecret: "file-history-refresh"})
	closeFixture(t, s)
	sinkBootstrapAdmin(t, s)
	owner, ownerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	replacementOwner, _ := fixUser(t, s, uuid.NewString()+"@example.test")
	oldSlug := "history-owner-" + uuid.NewString()[:8]
	renamedSlug := "history-renamed-" + uuid.NewString()[:8]
	mustCreateProblem(t, s, owner, oldSlug, uuid.Nil, false, false)
	oldFile := commitProblemTreeFixture(t, s, owner, oldSlug, "old.in", "old file")
	if err := s.storageService.DeleteProblemFiles(t.Context(), owner, oldSlug, []string{oldFile.ID}, "SQL identity delete", nil); err != nil {
		t.Fatal(err)
	}
	history, err := s.problemService.SectionHistory(owner, oldSlug, "testdata", 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	var deleteRevision problem.SectionRevision
	for _, item := range history.Items {
		if item.Reason == "SQL identity delete" {
			deleteRevision = item
			break
		}
	}
	if deleteRevision.ID == uuid.Nil {
		t.Fatal("missing testdata deletion revision")
	}
	beforeRename, err := s.problemService.Editor(owner, oldSlug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.RenameProblem(owner, oldSlug, problem.RenameProblemInput{
		Slug: renamedSlug, ExpectedProblemID: beforeRename.ID, ConfirmLinkLoss: true, Reason: "verify history identity",
	}); err != nil {
		t.Fatal(err)
	}
	mustCreateProblem(t, s, replacementOwner, oldSlug, uuid.Nil, false, false)
	newFile := commitProblemTreeFixture(t, s, replacementOwner, oldSlug, "replacement.in", "replacement file")

	path := "/problems/" + renamedSlug + "/history/testdata/" + deleteRevision.ID.String()
	detailResponse := doJSON(t, s, http.MethodGet, path, ownerToken, "")
	if detailResponse.Code != http.StatusOK {
		t.Fatalf("history detail after rename: %d %s", detailResponse.Code, detailResponse.Body.String())
	}
	var detail struct {
		Data struct {
			Data struct {
				Files       []storage.FileRecord `json:"files"`
				BeforeFiles []storage.FileRecord `json:"beforeFiles"`
			} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(detailResponse.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Data.Data.Files) != 0 || len(detail.Data.Data.BeforeFiles) != 1 || detail.Data.Data.BeforeFiles[0].ID != oldFile.ID {
		t.Fatalf("history manifests crossed problem identity: %+v", detail.Data.Data)
	}

	current, err := s.problemService.Editor(owner, renamedSlug)
	if err != nil {
		t.Fatal(err)
	}
	restore := problemTreeHTTPWrite(t, s, http.MethodPost, path+"/restore", ownerToken, current.SectionVersions.Testdata, map[string]any{
		"expectedRevision": current.SectionVersions.Testdata,
		"reason":           "restore the original file",
		"paths":            []string{"old.in"},
		"source":           "before",
	})
	if restore.Code != http.StatusOK {
		t.Fatalf("selective history restore after rename: %d %s", restore.Code, restore.Body.String())
	}
	replacement, err := s.problemService.Editor(replacementOwner, oldSlug)
	if err != nil {
		t.Fatal(err)
	}
	replacementFiles, err := s.storageService.ProblemFilesForProblem(t.Context(), replacement.ID, oldSlug)
	if err != nil || len(replacementFiles) != 1 || replacementFiles[0].ID != newFile.ID {
		t.Fatalf("selective restore changed replacement problem files: %+v %v", replacementFiles, err)
	}
	oldFiles, err := s.storageService.ProblemFilesForProblem(t.Context(), current.ID, renamedSlug)
	if err != nil || len(oldFiles) != 1 || oldFiles[0].ID != oldFile.ID {
		t.Fatalf("selective restore did not restore the original problem: %+v %v", oldFiles, err)
	}
}
