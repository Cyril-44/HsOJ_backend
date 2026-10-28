package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func (s *Server) forkProblem(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	if !s.domainService.AllowedByDefault(actor.ID, domain.GlobalDomainID, domain.PermProblemCreate) {
		httpx.Fail(w, r, 403, "forbidden", "problem creation permission denied", nil)
		return
	}
	var input struct {
		RevisionID uuid.UUID `json:"revisionId"`
	}
	if decode(r, &input) != nil || input.RevisionID == uuid.Nil {
		httpx.Fail(w, r, 400, "invalid_input", "choose a problem revision to copy", nil)
		return
	}
	slug := chi.URLParam(r, "slug")
	result, err := s.problemService.Fork(actor.ID, slug, input.RevisionID, func(snapshot *problem.HistoryDetail, target, reason string) (uuid.UUID, error) {
		return s.copyProblemSnapshot(r.Context(), actor.ID, slug, target, reason, snapshot)
	})
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, 201, result)
}

func (s *Server) copyProblemSnapshot(ctx context.Context, actor uuid.UUID, source, target, reason string, snapshot *problem.HistoryDetail) (uuid.UUID, error) {
	files, err := s.storageService.ProblemFilesAt(ctx, source, snapshot.Revision.FileManifestID)
	if err != nil {
		return uuid.Nil, err
	}
	paths := map[uuid.UUID]string{}
	ids := map[uuid.UUID]bool{}
	for _, file := range files {
		id, err := uuid.Parse(file.ID)
		if err != nil {
			return uuid.Nil, err
		}
		ids[id] = true
		paths[id] = file.Path
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return uuid.Nil, err
	}
	var document any
	if err = json.Unmarshal(raw, &document); err != nil {
		return uuid.Nil, err
	}
	_, err = problem.RemapFileIDs(document, func(id uuid.UUID) (uuid.UUID, error) { ids[id] = true; return id, nil })
	if err != nil {
		return uuid.Nil, err
	}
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
		return uuid.Nil, copyErr
	}
	remapped, err := problem.RemapFileIDs(document, func(id uuid.UUID) (uuid.UUID, error) { return uuid.Parse(copies[id].ID) })
	if err != nil {
		return uuid.Nil, err
	}
	raw, err = json.Marshal(remapped)
	if err != nil {
		return uuid.Nil, err
	}
	if err = json.Unmarshal(raw, snapshot); err != nil {
		return uuid.Nil, err
	}
	manifest := make([]storage.FileRecord, 0, len(files))
	for _, file := range files {
		id := uuid.MustParse(file.ID)
		next := copies[id]
		next.Path = file.Path
		manifest = append(manifest, next)
	}
	return s.storageService.StageForkManifest(ctx, actor, target, reason, manifest)
}
