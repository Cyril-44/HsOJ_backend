package api

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

// populateCompileArtifactPreviews restores the bounded compiler excerpt that
// existing submission detail/history clients display. Full logs stay in the
// private object store; this performs at most one 1 KiB read per revision.
func (s *Server) populateCompileArtifactPreviews(ctx context.Context, view *judge.SubmissionView) {
	cache := map[uuid.UUID]string{}
	populate := func(revision *judge.SubmissionRevision) {
		if revision == nil || revision.CompileOutput == nil || revision.CompileOutput.FileID == uuid.Nil {
			return
		}
		artifact := revision.CompileOutput
		if artifact.Preview != "" {
			cache[artifact.FileID] = artifact.Preview
			return
		}
		if preview, ok := cache[artifact.FileID]; ok {
			artifact.Preview = preview
			return
		}
		owner, problemID, slug, _, kind, recognized, err := s.judgeService.ArtifactStorageScope(artifact.FileID)
		if err != nil || !recognized || kind != "compileOutput" || owner != view.UserID || problemID != view.ProblemID || slug != view.ProblemSlug {
			return
		}
		record, err := s.storageService.PinnedRecord(ctx, artifact.FileID.String())
		if err != nil || record.OwnerID != owner || record.ProblemSlug != slug || (record.Category != storage.JudgeArtifact && record.Category != storage.UserData) {
			return
		}
		if record.Category == storage.JudgeArtifact {
			_, err = s.storageService.PrepareJudgeArtifact(ctx, artifact.FileID, owner, slug, record.Size, storage.JudgeArtifactScope{
				JobID: revision.JobID.String(), RunID: revision.RunID, Attempt: revision.RevisionNo,
				Kind: "compileOutput", SHA256: record.Checksum,
			})
			if err != nil {
				return
			}
		}
		preview, bytes, truncated, err := s.storageService.PreviewRecord(ctx, record)
		if err != nil {
			return
		}
		artifact.Preview = preview
		artifact.Bytes = bytes
		artifact.Truncated = artifact.Truncated || truncated
		cache[artifact.FileID] = preview
	}
	for i := range view.Revisions {
		populate(&view.Revisions[i])
	}
	populate(&view.CurrentRevision)
}

type caseFilePreview struct {
	Status       string  `json:"status"`
	Preview      *string `json:"preview,omitempty"`
	Bytes        int64   `json:"bytes"`
	Truncated    bool    `json:"truncated"`
	Downloadable bool    `json:"downloadable,omitempty"`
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
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	view, err := s.judgeService.CaseFileContext(ctx, actor.ID, id, revision, chi.URLParam(r, "caseId"))
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	files := view.Files
	previews := map[string]caseFilePreview{}
	canReadTests := view.Temporary && (actor.ID == view.UserID || s.auth.IsAdmin(actor.ID))
	if view.ContestID != uuid.Nil {
		canReadTests = view.CaseFilesAvailable
	} else if !view.Temporary {
		canReadTests = s.problemService.CanDownloadSubmissionTestdataIDTx(nil, actor.ID, view.ProblemID)
	}
	values := make([]caseFilePreview, len(files))
	var group sync.WaitGroup
	for index, file := range files {
		group.Add(1)
		go func() {
			defer group.Done()
			values[index] = s.readCaseFilePreview(ctx, view.Submission, file, canReadTests)
		}()
	}
	group.Wait()
	for i, file := range files {
		previews[file.Kind] = values[i]
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.Write(w, r, http.StatusOK, map[string]any{"artifacts": previews})
}

func (s *Server) readCaseFilePreview(ctx context.Context, submission judge.Submission, file judge.CaseFile, canReadTests bool) caseFilePreview {
	value := caseFilePreview{Status: "unavailable", Bytes: file.Artifact.Bytes, Truncated: file.Artifact.Truncated}
	test := file.Kind == "input" || file.Kind == "answer"
	protectedOutput := file.Kind == "output" || file.Kind == "stageAOutput" || file.Kind == "stderr" || file.Kind == "feed"
	if (test || protectedOutput) && !canReadTests {
		value.Status = "forbidden"
		return value
	}
	if file.Unavailable {
		return value
	}
	downloadCandidate := test && !submission.Temporary && submission.ContestID == uuid.Nil
	var record *storage.FileRecord
	if test && file.Artifact.FileID != uuid.Nil {
		saved, err := s.storageService.PinnedRecord(ctx, file.Artifact.FileID.String())
		if err != nil {
			return value
		}
		valid := saved.ProblemSlug == submission.ProblemSlug && (saved.Category == storage.TestData || saved.Category == storage.ProblemFile)
		if submission.Temporary {
			valid = saved.Category == storage.UserData && saved.OwnerID == submission.UserID
		}
		if !valid {
			value.Downloadable = false
			return value
		}
		record = &saved
	}
	if !test && file.Inline == nil && file.Artifact.FileID != uuid.Nil {
		saved, err := s.storageService.PinnedRecord(ctx, file.Artifact.FileID.String())
		if err != nil || (saved.Category != storage.JudgeArtifact && saved.Category != storage.UserData) || saved.OwnerID != submission.UserID || saved.ProblemSlug != submission.ProblemSlug {
			return value
		}
		record = &saved
	}
	text := file.Artifact.Preview
	if file.Inline != nil {
		text = *file.Inline
		if value.Bytes == 0 {
			value.Bytes = int64(len(text))
		}
	} else if text == "" && file.Artifact.FileID != uuid.Nil {
		var err error
		if record != nil {
			text, value.Bytes, value.Truncated, err = s.storageService.PreviewRecord(ctx, *record)
		} else {
			text, value.Bytes, value.Truncated, err = s.storageService.Preview(ctx, file.Artifact.FileID.String())
		}
		if err != nil {
			return value
		}
	}
	preview := clipFilePreview(text)
	value.Status, value.Preview = "ready", &preview
	value.Truncated = value.Truncated || value.Bytes > int64(len(preview))
	value.Downloadable = downloadCandidate && (file.Inline != nil || record != nil)
	return value
}
