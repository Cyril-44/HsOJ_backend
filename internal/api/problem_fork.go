package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
	teamModel "hsoj/internal/team"
)

func (s *Server) forkProblem(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	if !s.teamService.AllowedByDefault(actor.ID, uuid.Nil, teamModel.PermProblemCreate) {
		httpx.Fail(w, r, 403, "forbidden", "problem creation permission denied", nil)
		return
	}
	var input struct {
		RevisionID uuid.UUID `json:"revisionId"`
		Slug       string    `json:"slug"`
	}
	if decode(r, &input) != nil || input.RevisionID == uuid.Nil {
		httpx.Fail(w, r, 400, "invalid_input", "choose a problem revision to copy", nil)
		return
	}
	slug := chi.URLParam(r, "slug")
	result, err := s.problemService.Fork(actor.ID, slug, input.Slug, input.RevisionID, func(snapshot *problem.HistoryDetail, target, reason string) (problem.FinishFork, error) {
		return s.copyProblemSnapshot(r.Context(), actor.ID, slug, target, reason, snapshot)
	})
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 201, result)
}

func (s *Server) copyProblemSnapshot(ctx context.Context, actor uuid.UUID, source, target, reason string, snapshot *problem.HistoryDetail) (problem.FinishFork, error) {
	files, err := s.storageService.ProblemFilesAt(ctx, source, snapshot.Revision.FileManifestID)
	if err != nil {
		return nil, err
	}
	paths := map[uuid.UUID]string{}
	ids := map[uuid.UUID]bool{}
	for _, file := range files {
		id, err := uuid.Parse(file.ID)
		if err != nil {
			return nil, err
		}
		ids[id] = true
		paths[id] = file.Path
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	var document any
	if err = json.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	_, err = problem.RemapFileIDs(document, func(id uuid.UUID) (uuid.UUID, error) { ids[id] = true; return id, nil })
	if err != nil {
		return nil, err
	}
	requestCtx := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan uuid.UUID, len(ids))
	for id := range ids {
		jobs <- id
	}
	close(jobs)
	copies := map[uuid.UUID]storage.FileRecord{}
	var mu sync.Mutex
	var copyErr error
	var workers sync.WaitGroup
	for n := 0; n < min(8, len(ids)); n++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for id := range jobs {
				if ctx.Err() != nil {
					return
				}
				original, err := s.storageService.PinnedRecord(ctx, id.String())
				if err == nil && (original.ProblemSlug != source || original.Category != storage.TestData && original.Category != storage.ProblemFile) {
					err = storage.ErrForbidden
				}
				var cloned storage.FileRecord
				if err == nil {
					name := original.Name
					if path, ok := paths[id]; ok {
						name = path
					}
					cloned, err = s.storageService.ClonePinned(ctx, id.String(), actor, original.Category, target, name)
				}
				mu.Lock()
				if err != nil {
					if copyErr == nil {
						copyErr = err
						cancel()
					}
				} else {
					copies[id] = cloned
				}
				mu.Unlock()
			}
		}()
	}
	workers.Wait()
	if copyErr != nil {
		return nil, copyErr
	}
	remapped, err := problem.RemapFileIDs(document, func(id uuid.UUID) (uuid.UUID, error) { return uuid.Parse(copies[id].ID) })
	if err != nil {
		return nil, err
	}
	raw, err = json.Marshal(remapped)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, snapshot); err != nil {
		return nil, err
	}
	staged := make([]storage.FileRecord, 0, len(copies))
	for _, file := range copies {
		staged = append(staged, file)
	}
	return func(tx *sql.Tx, problemID uuid.UUID, slug, reason string) (uuid.UUID, error) {
		return s.storageService.CommitProblemFork(requestCtx, tx, actor, problemID, target, slug, reason, staged)
	}, nil
}
