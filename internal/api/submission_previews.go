package api

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

type caseFilePreview struct {
	Status    string  `json:"status"`
	Preview   *string `json:"preview,omitempty"`
	Bytes     int64   `json:"bytes"`
	Truncated bool    `json:"truncated"`
}

func clipFilePreview(text string) string {
	text = strings.ToValidUTF8(text, "�")
	if len(text) <= storage.PreviewBytes {
		return text
	}
	end := storage.PreviewBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

func (s *Server) submissionCasePreviews(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "submissionId"))
	revision, revisionErr := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil || revisionErr != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid submission or revision id", nil)
		return
	}
	view, err := s.judgeService.View(actor.ID, id)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	files, err := s.judgeService.CaseFiles(actor.ID, id, revision, chi.URLParam(r, "caseId"))
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	previews := map[string]caseFilePreview{}
	canReadTests := view.Temporary && (actor.ID == view.UserID || s.auth.IsAdmin(actor.ID))
	if !view.Temporary {
		canReadTests = s.problemService.Can(actor.ID, view.ProblemSlug, problem.PermissionEdit)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	for _, file := range files {
		value := caseFilePreview{Status: "unavailable", Bytes: file.Artifact.Bytes, Truncated: file.Artifact.Truncated}
		if (file.Kind == "input" || file.Kind == "answer") && !canReadTests {
			value.Status = "forbidden"
			previews[file.Kind] = value
			continue
		}
		text := file.Artifact.Preview
		if (file.Kind == "input" || file.Kind == "answer") && file.Artifact.FileID != uuid.Nil {
			record, err := s.storageService.PinnedRecord(ctx, file.Artifact.FileID.String())
			valid := record.ProblemSlug == view.ProblemSlug && (record.Category == storage.TestData || record.Category == storage.ProblemFile)
			if view.Temporary {
				valid = record.Category == storage.UserData && record.OwnerID == view.UserID
			}
			if err != nil || !valid {
				previews[file.Kind] = value
				continue
			}
		}
		if file.Inline != nil {
			text = *file.Inline
			value.Bytes = int64(len(text))
		} else if text == "" && file.Artifact.FileID != uuid.Nil {
			var err error
			text, value.Bytes, value.Truncated, err = s.storageService.Preview(ctx, file.Artifact.FileID.String())
			if err != nil {
				previews[file.Kind] = value
				continue
			}
		}
		preview := clipFilePreview(text)
		value.Status, value.Preview = "ready", &preview
		value.Truncated = value.Truncated || value.Bytes > int64(len(preview))
		previews[file.Kind] = value
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.Write(w, r, http.StatusOK, map[string]any{"artifacts": previews})
}
