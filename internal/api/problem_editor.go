package api

import (
	"encoding/json"
	"errors"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
	"net/http"
	"strings"
)

func (s *Server) problemEditor(w http.ResponseWriter, r *http.Request) {
	user, _ := s.auth.ContextUser(r.Context())
	snapshot, err := s.problemService.Editor(user.ID, chi.URLParam(r, "slug"))
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, snapshot)
}

func (s *Server) patchProblemEditor(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	var input problem.EditorPatch
	if decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid editor patch", nil)
		return
	}
	ack, err := s.problemService.PatchEditor(actor.ID, chi.URLParam(r, "slug"), input)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, ack)
}
func (s *Server) problemEditorTestdata(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	data, err := s.problemService.EditorTestdata(actor.ID, chi.URLParam(r, "slug"))
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, data)
}
func (s *Server) problemHistory(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	page, size := parsePageParams(r, 20, 100)
	data, err := s.problemService.History(actor.ID, chi.URLParam(r, "slug"), r.URL.Query().Get("kind"), page, size)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, data)
}

func (s *Server) problemSectionHistory(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	page, size := parsePageParams(r, 20, 100)
	data, err := s.problemService.SectionHistory(actor.ID, chi.URLParam(r, "slug"), chi.URLParam(r, "section"), page, size)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, data)
}

func (s *Server) problemSectionHistoryDetail(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid revision ID", nil)
		return
	}
	slug := chi.URLParam(r, "slug")
	section := chi.URLParam(r, "section")
	data, err := s.problemService.SectionHistoryDetail(actor.ID, slug, section, id)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	if section == "testdata" && s.storageService != nil {
		snaps, snapErr := s.problemService.TestdataSectionManifests(actor.ID, slug, id)
		if snapErr != nil {
			s.writeProblemError(w, r, snapErr)
			return
		}
		afterFiles, readErr := s.storageService.ProblemFilesAt(r.Context(), slug, snaps.AfterManifestID)
		if readErr != nil {
			s.writeStorageError(w, r, readErr)
			return
		}
		beforeFiles, readErr := s.storageService.ProblemFilesAt(r.Context(), slug, snaps.BeforeManifestID)
		if readErr != nil {
			s.writeStorageError(w, r, readErr)
			return
		}
		var changes []storage.ProblemFileChange
		if snaps.Action == "files_upload" && snaps.OperationID != uuid.Nil && snaps.AfterManifestID != uuid.Nil {
			changes, readErr = s.storageService.ProblemFileOperationChanges(r.Context(), slug, snaps.OperationID, snaps.AfterManifestID)
			if readErr != nil {
				s.writeStorageError(w, r, readErr)
				return
			}
		} else {
			changes = storage.ProblemFileChanges(beforeFiles, afterFiles)
		}
		if afterFiles == nil {
			afterFiles = []storage.FileRecord{}
		}
		if beforeFiles == nil {
			beforeFiles = []storage.FileRecord{}
		}
		if changes == nil {
			changes = []storage.ProblemFileChange{}
		}
		merged := map[string]any{}
		if len(data.Data) > 0 {
			_ = json.Unmarshal(data.Data, &merged)
		}
		merged["files"] = afterFiles
		merged["beforeFiles"] = beforeFiles
		merged["changes"] = changes
		encoded, marshalErr := json.Marshal(merged)
		if marshalErr != nil {
			s.writeProblemError(w, r, marshalErr)
			return
		}
		data.Data = encoded
	}
	httpx.Write(w, r, http.StatusOK, data)
}

func (s *Server) restoreProblemSection(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	var input struct {
		ExpectedRevision int      `json:"expectedRevision"`
		Reason           string   `json:"reason"`
		Paths            []string `json:"paths,omitempty"`
		Source           string   `json:"source,omitempty"`
		Replace          bool     `json:"replace,omitempty"`
	}
	if err != nil || decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid section restore request", nil)
		return
	}
	slug := chi.URLParam(r, "slug")
	section := chi.URLParam(r, "section")
	if len(input.Paths) == 0 {
		if input.Source != "" || input.Replace {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid section restore options", nil)
			return
		}
		data, err := s.problemService.RestoreSection(actor.ID, slug, section, id, input.ExpectedRevision, input.Reason)
		if err != nil {
			s.writeProblemError(w, r, err)
			return
		}
		httpx.Write(w, r, http.StatusOK, data)
		return
	}
	if section != "testdata" || input.ExpectedRevision < 1 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid file restore request", nil)
		return
	}
	source := input.Source
	if source == "" {
		source = "after"
	}
	if source != "before" && source != "after" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid snapshot source", nil)
		return
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		reason = "恢复选定题目文件"
	}
	if len([]rune(reason)) > 500 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "reason is too long", nil)
		return
	}
	snaps, err := s.problemService.TestdataSectionManifests(actor.ID, slug, id)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	manifest := snaps.AfterManifestID
	if source == "before" {
		manifest = snaps.BeforeManifestID
	}
	if manifest == uuid.Nil {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "file snapshot not found", nil)
		return
	}
	historical, err := s.storageService.ProblemFilesAt(r.Context(), slug, manifest)
	if err != nil {
		s.writeProblemTreeError(w, r, err)
		return
	}
	var blocked map[uuid.UUID][]problem.FileReference
	ctx := storage.WithProblemWrite(r.Context(), &storage.ProblemWriteReceipt{ExpectedRevision: input.ExpectedRevision})
	err = s.storageService.RestoreProblemTreeFiles(
		ctx, actor.ID, slug, uuid.New(), manifest, input.Paths,
		historical, input.Replace, reason,
		s.problemTreeReferenceGuard(actor.ID, slug, &blocked),
	)
	if errors.Is(err, errFileSelectionInUse) {
		httpx.Fail(w, r, http.StatusConflict, "file_in_use", "selection contains referenced files; no files were changed", map[string]any{"files": blocked})
		return
	}
	if err != nil {
		s.writeProblemTreeError(w, r, err)
		return
	}
	snapshot, err := s.problemService.Editor(actor.ID, slug)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	ack := problem.EditorAcknowledgement{
		Version:             snapshot.Version,
		SectionVersions:     snapshot.SectionVersions,
		RevisionID:          snapshot.CurrentRevision.ID,
		PublishedRevisionID: snapshot.PublishedRevisionID,
		UpdatedAt:           snapshot.UpdatedAt,
	}
	httpx.Write(w, r, http.StatusOK, ack)
}
func (s *Server) publishProblemEditor(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	var input struct {
		ExpectedRevisions problem.SectionVersions `json:"expectedRevisions"`
		Reason            string                  `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid publish request", nil)
		return
	}
	data, err := s.problemService.PublishEditor(actor.ID, chi.URLParam(r, "slug"), input.ExpectedRevisions, input.Reason)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, data)
}
