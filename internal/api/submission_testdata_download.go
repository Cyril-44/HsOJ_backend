package api

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

// submissionCaseTestdata downloads only the input or answer pinned to the
// requested immutable judgment revision and testcase.
func (s *Server) submissionCaseTestdata(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.auth.ContextUser(r.Context())
	if !ok {
		httpx.Fail(w, r, http.StatusUnauthorized, "unauthorized", "login required", nil)
		return
	}
	submissionID, err := uuid.Parse(chi.URLParam(r, "submissionId"))
	revisionID, revisionErr := uuid.Parse(chi.URLParam(r, "revisionId"))
	kind := chi.URLParam(r, "kind")
	if err != nil || revisionErr != nil || (kind != "input" && kind != "answer") {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission testdata request", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	view, err := s.judgeService.CaseFileContext(ctx, actor.ID, submissionID, revisionID, chi.URLParam(r, "caseId"))
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	// Contest and temporary records retain their dedicated file boundaries.
	if view.Temporary || view.ContestID != uuid.Nil {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	// This policy includes effective editors and administrators, and otherwise
	// grants current problem viewers only when its persisted policy is enabled.
	if !s.problemService.CanDownloadSubmissionTestdataIDTx(nil, actor.ID, view.ProblemID) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	var target *uuid.UUID
	for _, file := range view.Files {
		if file.Kind == kind {
			target = &file.Artifact.FileID
			break
		}
	}
	if target == nil {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "case testdata is unavailable", nil)
		return
	}
	var content string
	if *target == uuid.Nil {
		content, err = s.judgeService.CaseFileTestdataText(ctx, actor.ID, submissionID, revisionID, chi.URLParam(r, "caseId"), kind)
	} else {
		record, recordErr := s.storageService.PinnedRecord(ctx, target.String())
		if recordErr != nil || record.ProblemSlug != view.ProblemSlug || (record.Category != storage.TestData && record.Category != storage.ProblemFile) {
			s.writeStorageError(w, r, storage.ErrForbidden)
			return
		}
		content, err = s.storageService.GetPinned(ctx, record.ID)
	}
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	filename := "case-input.in"
	if kind == "answer" {
		filename = "case-answer.out"
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(content))
}
