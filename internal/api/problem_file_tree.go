package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

type problemFileTreeOperationInput struct {
	storage.TreeOperation
	OperationID string `json:"operationId,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func (s *Server) writeProblemTreeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, storage.ErrTreeCollision):
		httpx.Fail(w, r, http.StatusConflict, "path_exists", "destination path already exists; explicit replacement is available", nil)
	case errors.Is(err, storage.ErrTreeCycle):
		httpx.Fail(w, r, http.StatusConflict, "invalid_destination", "directory cannot be moved or copied into itself or a descendant", nil)
	default:
		s.writeStorageError(w, r, err)
	}
}

func (s *Server) problemTreeReferenceGuard(
	actor uuid.UUID,
	slug string,
	blocked *map[uuid.UUID][]problem.FileReference,
) storage.ProblemTreeGuard {
	return func(tx *sql.Tx, ids []uuid.UUID) error {
		if err := s.problemFileWriteGuard(actor, slug)(tx); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		refs, err := s.problemService.EditableFileReferencesInTx(actor, slug, ids, tx)
		if err != nil {
			return err
		}
		if len(refs) > 0 {
			*blocked = refs
			return errFileSelectionInUse
		}
		return nil
	}
}

func problemTreeOperationID(value string) (uuid.UUID, error) {
	if strings.TrimSpace(value) == "" {
		return uuid.New(), nil
	}
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, storage.ErrInvalid
	}
	return id, nil
}

func (s *Server) problemFileOperations(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	var input problemFileTreeOperationInput
	if decode(r, &input) != nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	operation, err := problemTreeOperationID(input.OperationID)
	if err != nil {
		s.writeProblemTreeError(w, r, err)
		return
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		reason = "管理题目文件"
	}
	actor, _ := s.auth.ContextUser(r.Context())
	var blocked map[uuid.UUID][]problem.FileReference
	err = s.storageService.ApplyProblemTreeOperation(
		r.Context(), actor.ID, slug, operation, input.TreeOperation, reason,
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
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": s.storageService.ProblemFiles(slug)})
}

type problemFileRestoreInput struct {
	Paths   []string `json:"paths"`
	Source  string   `json:"source,omitempty"`
	Replace bool     `json:"replace,omitempty"`
	Reason  string   `json:"reason,omitempty"`
}

func (s *Server) problemHistoryRestoreFiles(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	revisionID, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil || revisionID == uuid.Nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid revision ID", nil)
		return
	}
	var input problemFileRestoreInput
	if decode(r, &input) != nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	source := input.Source
	if source == "" {
		source = "after"
	}
	if source != "before" && source != "after" {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	revisionID, err = s.problemFileHistorySourceRevision(actor.ID, slug, revisionID)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	revision, beforeManifest, err := s.problemService.FileHistoryReferences(actor.ID, slug, revisionID)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	manifest := revision.FileManifestID
	if source == "before" {
		manifest = beforeManifest
	}
	historical, err := s.storageService.ProblemFilesAt(r.Context(), slug, manifest)
	if err != nil {
		s.writeProblemTreeError(w, r, err)
		return
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		reason = "恢复选定题目文件"
	}
	var blocked map[uuid.UUID][]problem.FileReference
	err = s.storageService.RestoreProblemTreeFiles(
		r.Context(), actor.ID, slug, uuid.New(), manifest, input.Paths,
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
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": s.storageService.ProblemFiles(slug)})
}
