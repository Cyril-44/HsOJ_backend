package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func (s *Server) forkTemporarySubmission(w http.ResponseWriter, r *http.Request) {
	if !s.temporaryAllowed(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "submissionId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid submission ID", nil)
		return
	}
	source, err := s.judgeService.TemporaryFork(actor.ID, id)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	config, err := problem.ParseJudgeConfig(source.Snapshot.Revision.TypeConfig)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	files := []temporaryUploadedFile{}
	add := func(name string, asset problem.JudgeAsset) error {
		var file storage.FileRecord
		if asset.FileID != uuid.Nil {
			original, err := s.storageService.PinnedRecord(r.Context(), asset.FileID.String())
			if err != nil {
				return err
			}
			if original.Category != storage.UserData || original.OwnerID != source.OwnerID {
				return storage.ErrForbidden
			}
			file, err = s.storageService.ClonePinned(r.Context(), asset.FileID.String(), actor.ID, storage.UserData, "", name)
			if err != nil {
				return err
			}
		} else {
			if !asset.NonEmpty() {
				return nil
			}
			record, err := s.storageService.PutNamed(r.Context(), storage.UserData, actor.ID, "", name, asset.Text, "text/plain")
			if err != nil {
				return err
			}
			file = *record
		}
		preview, _, truncated, err := s.storageService.Preview(r.Context(), file.ID)
		if err != nil {
			return err
		}
		files = append(files, temporaryUploadedFile{Name: name, FileID: file.ID, Size: file.Size, Preview: preview, Truncated: truncated})
		return nil
	}
	for _, item := range source.Snapshot.Cases {
		if err = add(item.Name+".in", problem.JudgeAsset{FileID: item.InputFileID}); err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		if item.AnswerFileID != uuid.Nil {
			if err = add(item.Name+".out", problem.JudgeAsset{FileID: item.AnswerFileID}); err != nil {
				s.writeStorageError(w, r, err)
				return
			}
		}
	}
	if config.Checker != nil && config.Checker.Source != nil {
		if err = add("checker.cpp", *config.Checker.Source); err != nil {
			s.writeStorageError(w, r, err)
			return
		}
	}
	if config.Interactor != nil {
		if err = add("interactor.cpp", *config.Interactor); err != nil {
			s.writeStorageError(w, r, err)
			return
		}
	}
	for _, header := range config.Headers {
		if err = add(header.Name, header.Source); err != nil {
			s.writeStorageError(w, r, err)
			return
		}
	}
	httpx.Write(w, r, 200, map[string]any{"typeCode": source.Snapshot.Revision.TypeCode, "language": source.Language, "timeLimitMs": source.Snapshot.Revision.TimeLimitMS, "memoryLimitKb": source.Snapshot.Revision.MemoryLimitKB, "files": files})
}
