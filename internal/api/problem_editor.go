package api

import (
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
	"net/http"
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
	data, err := s.problemService.SectionHistoryDetail(actor.ID, chi.URLParam(r, "slug"), chi.URLParam(r, "section"), id)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, data)
}

func (s *Server) restoreProblemSection(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	var input struct {
		ExpectedRevision int    `json:"expectedRevision"`
		Reason           string `json:"reason"`
	}
	if err != nil || decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid section restore request", nil)
		return
	}
	data, err := s.problemService.RestoreSection(actor.ID, chi.URLParam(r, "slug"), chi.URLParam(r, "section"), id, input.ExpectedRevision, input.Reason)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, data)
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

func (s *Server) problemHistoryFiles(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid revision ID", nil)
		return
	}
	id, err = s.problemFileHistorySourceRevision(actor.ID, chi.URLParam(r, "slug"), id)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	revision, prior, err := s.problemService.FileHistoryReferences(actor.ID, chi.URLParam(r, "slug"), id)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	source := r.URL.Query().Get("source")
	if source == "" {
		source = "after"
	}
	if source != "before" && source != "after" {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	manifest := revision.FileManifestID
	if source == "before" {
		manifest = prior
	}
	files, err := s.storageService.ProblemFilesAt(r.Context(), chi.URLParam(r, "slug"), manifest)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	var changes []storage.ProblemFileChange
	if revision.Action == "files_upload" {
		changes, err = s.storageService.ProblemFileOperationChanges(r.Context(), chi.URLParam(r, "slug"), revision.OperationID, revision.FileManifestID)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
	} else if source == "after" {
		before, readErr := s.storageService.ProblemFilesAt(r.Context(), chi.URLParam(r, "slug"), prior)
		if readErr != nil {
			s.writeStorageError(w, r, readErr)
			return
		}
		changes = storage.ProblemFileChanges(before, files)
	} else {
		after, readErr := s.storageService.ProblemFilesAt(r.Context(), chi.URLParam(r, "slug"), revision.FileManifestID)
		if readErr != nil {
			s.writeStorageError(w, r, readErr)
			return
		}
		changes = storage.ProblemFileChanges(files, after)
	}
	httpx.Write(w, r, 200, map[string]any{"items": files, "changes": changes, "revision": revision.RevisionNo, "source": source})
}

func (s *Server) problemFileHistorySourceRevision(actor uuid.UUID, slug string, id uuid.UUID) (uuid.UUID, error) {
	section, err := s.problemService.SectionHistoryDetail(actor, slug, "testdata", id)
	if err != nil {
		return uuid.Nil, err
	}
	if section.SourceRevisionID == uuid.Nil {
		return uuid.Nil, problem.ErrNotFound
	}
	return section.SourceRevisionID, nil
}
