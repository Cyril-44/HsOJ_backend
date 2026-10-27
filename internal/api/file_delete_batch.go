package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

var errFileSelectionInUse = errors.New("file selection is referenced")

func deleteSelectionInput(r *http.Request, field string) ([]string, string, error) {
	var input struct {
		FileIDs []string `json:"fileIds"`
		NodeIDs []string `json:"nodeIds"`
		Reason  string   `json:"reason"`
	}
	if err := decode(r, &input); err != nil {
		return nil, "", storage.ErrInvalid
	}
	ids := input.FileIDs
	if field == "nodeIds" {
		ids = input.NodeIDs
	}
	ids, err := storage.NormalizeDeleteIDs(ids)
	reason := strings.TrimSpace(input.Reason)
	if len(reason) > 2048 {
		return nil, "", storage.ErrInvalid
	}
	if reason == "" {
		reason = "删除文件（软删，保留历史）"
	}
	return ids, reason, err
}

func (s *Server) problemFileDeleteBatch(w http.ResponseWriter, r *http.Request) {
	slug, ok := s.problemFileSpace(w, r)
	if !ok {
		return
	}
	ids, reason, err := deleteSelectionInput(r, "fileIds")
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	s.deleteProblemFileSelection(w, r, slug, ids, reason)
}

func (s *Server) deleteProblemFileSelection(w http.ResponseWriter, r *http.Request, slug string, ids []string, reason string) {
	actor, _ := s.auth.ContextUser(r.Context())
	normalized, err := storage.NormalizeDeleteIDs(ids)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	ids = normalized
	fileIDs := make([]uuid.UUID, len(ids))
	for i, id := range ids {
		fileIDs[i] = uuid.MustParse(id)
	}
	var blocked map[uuid.UUID][]problem.FileReference
	err = s.storageService.DeleteProblemFiles(r.Context(), actor.ID, slug, ids, reason, func(tx *sql.Tx) error {
		var err error
		blocked, err = s.problemService.EditableFileReferencesInTx(actor.ID, slug, fileIDs, tx)
		if err != nil {
			return err
		}
		if len(blocked) > 0 {
			return errFileSelectionInUse
		}
		return nil
	})
	if errors.Is(err, errFileSelectionInUse) {
		details := map[string]any{"files": blocked}
		if len(ids) == 1 {
			details["references"] = blocked[fileIDs[0]]
		}
		httpx.Fail(w, r, http.StatusConflict, "file_in_use", "selection contains referenced files; no files were deleted", details)
		return
	}
	if err != nil {
		if errors.Is(err, problem.ErrNotFound) || errors.Is(err, problem.ErrUnauthorized) {
			s.writeProblemError(w, r, err)
		} else {
			s.writeStorageError(w, r, err)
		}
		return
	}
	if s.stateStore == nil {
		s.auditLog.Record("problem", "file_delete", actor.ID, "problem", slug, "hide file selection", reason, map[string]any{"fileIds": ids})
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true, "fileIds": ids, "count": len(ids)})
}

func (s *Server) driveDeleteBatch(w http.ResponseWriter, r *http.Request) {
	ids, reason, err := deleteSelectionInput(r, "nodeIds")
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	s.deleteDriveSelection(w, r, ids, reason)
}
func (s *Server) deleteDriveSelection(w http.ResponseWriter, r *http.Request, ids []string, reason string) {
	actor, _ := s.auth.ContextUser(r.Context())
	if err := s.storageService.DeleteNodes(r.Context(), actor.ID, ids, reason); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	if s.stateStore == nil {
		s.auditLog.Record("user", "file_delete_batch", actor.ID, "drive", actor.ID.String(), "hide drive selection", reason, map[string]any{"nodeIds": ids})
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true, "nodeIds": ids, "count": len(ids)})
}
