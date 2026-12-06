package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"hsoj/internal/judge"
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
	type copyTask struct {
		name  string
		asset problem.JudgeAsset
	}
	tasks := []copyTask{}
	add := func(name string, asset problem.JudgeAsset) {
		if asset.Provided() {
			tasks = append(tasks, copyTask{name, asset})
		}
	}
	for _, item := range source.Snapshot.Cases {
		add(item.Name+".in", problem.JudgeAsset{FileID: item.InputFileID})
		add(item.Name+".out", problem.JudgeAsset{FileID: item.AnswerFileID})
	}
	if config.Checker != nil && config.Checker.Source != nil {
		add("checker.cpp", *config.Checker.Source)
	}
	if config.Interactor != nil {
		add("interactor.cpp", *config.Interactor)
	}
	for _, header := range config.Headers {
		add(header.Name, header.Source)
	}
	for _, task := range tasks {
		if task.asset.FileID == uuid.Nil {
			continue
		}
		artifact, err := s.judgeService.IsJudgeArtifact(task.asset.FileID)
		if err != nil || artifact {
			s.writeJudgeError(w, r, judge.ErrInvalidSubmission)
			return
		}
	}
	files := make([]temporaryUploadedFile, len(tasks))
	group, ctx := errgroup.WithContext(r.Context())
	group.SetLimit(6)
	for i, task := range tasks {
		group.Go(func() error {
			name, asset := task.name, task.asset
			var file storage.FileRecord
			var err error
			if asset.FileID != uuid.Nil {
				file, err = s.storageService.CloneOwnedUserdata(ctx, asset.FileID.String(), source.OwnerID, actor.ID, name)
				if err != nil {
					return err
				}
			} else {
				if !asset.Provided() {
					return nil
				}
				content := ""
				if asset.Text != nil {
					content = *asset.Text
				}
				record, err := s.storageService.PutNamed(ctx, storage.UserData, actor.ID, "", name, content, "text/plain")
				if err != nil {
					return err
				}
				file = *record
			}
			preview, _, truncated, err := s.storageService.PreviewRecord(ctx, file)
			if err != nil {
				return err
			}
			files[i] = temporaryUploadedFile{Name: name, FileID: file.ID, Size: file.Size, Preview: preview, Truncated: truncated}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"typeCode": source.Snapshot.Revision.TypeCode, "language": source.Language, "timeLimitMs": source.Snapshot.Revision.TimeLimitMS, "memoryLimitKb": source.Snapshot.Revision.MemoryLimitKB, "files": files})
}
