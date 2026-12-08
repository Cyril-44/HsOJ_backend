package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
	teamModel "hsoj/internal/team"
)

const contestBatchPreparationWorkers = 2

type contestBatchInputStore interface {
	StoreContestBatchInput(context.Context, uuid.UUID, string, io.Reader, int64) (uuid.UUID, error)
	OpenContestBatchInput(context.Context, uuid.UUID, uuid.UUID) (io.ReadCloser, error)
}

type contestBatchProgressKey struct{}

type contestBatchProgressFunc func(judge.ContestBatchPreparation)

func withContestBatchProgress(ctx context.Context, publish contestBatchProgressFunc) context.Context {
	return context.WithValue(ctx, contestBatchProgressKey{}, publish)
}

func publishContestBatchProgress(r *http.Request, progress judge.ContestBatchPreparation) {
	if publish, ok := r.Context().Value(contestBatchProgressKey{}).(contestBatchProgressFunc); ok {
		publish(progress)
	}
}

func (s *Server) contestBatchImportObserver(r *http.Request, actorID, uploadID uuid.UUID, progress bool, fileIndex, fileCount int) func(int64, int64) {
	legacy := s.importDownloadObserver(r, actorID, uploadID, progress, fileIndex, fileCount)
	return func(bytes, total int64) {
		if legacy != nil {
			legacy(bytes, total)
		}
		publishContestBatchProgress(r, judge.ContestBatchPreparation{
			Phase: "downloading", FileIndex: fileIndex, FileCount: fileCount,
			Bytes: bytes, TotalBytes: total,
		})
	}
}

type contestBatchResponseCapture struct {
	header http.Header
	status int
	body   strings.Builder
}

func (w *contestBatchResponseCapture) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *contestBatchResponseCapture) WriteHeader(status int) { w.status = status }

func (w *contestBatchResponseCapture) Write(p []byte) (int, error) {
	if w.status == 0 || w.status >= 400 {
		return w.body.Write(p)
	}
	return len(p), nil
}

type contestBatchCountingReader struct {
	r io.Reader
	n int64
}

func (r *contestBatchCountingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}

// createContestBatch accepts the request only after its body has been fully
// received and stored in the private object store. Parsing and job creation
// continue under the durable preparation lease.
func (s *Server) createContestBatch(w http.ResponseWriter, r *http.Request) {
	if s.redis == nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "preparation_unavailable", "contest batch preparation is unavailable", nil)
		return
	}
	actor, ok := s.auth.ContextUser(r.Context())
	if !ok {
		httpx.Fail(w, r, http.StatusUnauthorized, "unauthorized", "login required", nil)
		return
	}
	contestID, ok := contestBatchPathID(w, r, "contestId")
	if !ok {
		return
	}
	contest, err := s.teamService.ContestBatchTarget(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	access, err := s.teamService.ContestAccess(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	if !access.BatchTest {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "contest batch-test permission required", nil)
		return
	}
	if err := s.judgeService.CheckContestBatchIntake(r.Context(), actor.ID); err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, contestBatchMultipartLimit)
	counted := &contestBatchCountingReader{r: r.Body}
	contentType := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType, _, mediaErr := mime.ParseMediaType(contentType)
	if mediaErr != nil || (mediaType != "multipart/form-data" && mediaType != "application/json") {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest batch content type", nil)
		return
	}
	size := r.ContentLength
	if size == 0 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest batch request body must not be empty", nil)
		return
	}
	inputID, err := s.contestBatchInputs.StoreContestBatchInput(r.Context(), actor.ID, contentType, counted, size)
	if err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "contest batch upload exceeds the size limit", nil)
		} else {
			s.writeStorageError(w, r, err)
		}
		return
	}
	if size < 0 {
		size = counted.n
	}
	if size == 0 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest batch request body must not be empty", nil)
		return
	}
	view, err := s.judgeService.ReserveContestBatch(r.Context(), actor.ID, contestID, inputID, contentType, size, contest.ConfigRevision)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, view)
}

func (s *Server) runContestBatchPreparation(ctx context.Context) {
	for i := 0; i < contestBatchPreparationWorkers; i++ {
		go s.contestBatchPreparationWorker(ctx)
	}
}

func (s *Server) contestBatchPreparationWorker(ctx context.Context) {
	for ctx.Err() == nil {
		upload, err := s.judgeService.ClaimContestBatchPreparation(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("contest batch preparation claim failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if upload == nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		s.prepareClaimedContestBatch(ctx, *upload)
	}
}

func (s *Server) prepareClaimedContestBatch(parent context.Context, upload judge.ContestBatchUpload) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() {
		ticker := time.NewTicker(12 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.judgeService.UpdateContestBatchPreparation(ctx, upload, judge.ContestBatchPreparation{Phase: ""}); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	if err := s.judgeService.UpdateContestBatchPreparation(ctx, upload, judge.ContestBatchPreparation{Phase: "parsing"}); err != nil {
		return
	}
	requestCtx := auth.WithUser(ctx, auth.User{ID: upload.OwnerID})
	requestCtx = withContestBatchProgress(requestCtx, func(progress judge.ContestBatchPreparation) {
		if err := s.judgeService.UpdateContestBatchPreparation(ctx, upload, progress); err != nil {
			cancel()
		}
	})
	preflightReq, _ := http.NewRequestWithContext(requestCtx, http.MethodPost, "/contests/"+upload.ContestID.String()+"/batches", http.NoBody)
	if contest, err := s.teamService.ContestBatchTarget(upload.OwnerID, upload.ContestID, time.Now().UTC()); err != nil {
		recorder := &contestBatchResponseCapture{}
		s.writeContestBatchAccessError(recorder, preflightReq, err)
		failure := contestBatchPreparationFailure(recorder)
		s.failContestBatchPreparation(upload, failure.Code, failure.Message, failure.Details)
		return
	} else if contest.ConfigRevision != upload.ConfigRevision {
		recorder := &contestBatchResponseCapture{}
		s.writeContestBatchError(recorder, preflightReq, teamModel.ErrContestConfigConflict)
		failure := contestBatchPreparationFailure(recorder)
		s.failContestBatchPreparation(upload, failure.Code, failure.Message, failure.Details)
		return
	}
	access, accessErr := s.teamService.ContestAccess(upload.OwnerID, upload.ContestID, time.Now().UTC())
	if accessErr != nil || !access.BatchTest {
		if accessErr == nil {
			accessErr = teamModel.ErrForbidden
		}
		recorder := &contestBatchResponseCapture{}
		s.writeContestBatchAccessError(recorder, preflightReq, accessErr)
		failure := contestBatchPreparationFailure(recorder)
		s.failContestBatchPreparation(upload, failure.Code, failure.Message, failure.Details)
		return
	}
	body, err := s.contestBatchInputs.OpenContestBatchInput(ctx, upload.OwnerID, upload.InputID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.failContestBatchPreparation(upload, "input_unavailable", "staged contest batch input is unavailable", nil)
		return
	}
	defer body.Close()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, "/contests/"+upload.ContestID.String()+"/batches", body)
	if err != nil {
		s.failContestBatchPreparation(upload, "input_unavailable", "staged contest batch input is unavailable", nil)
		return
	}
	req.Header.Set("Content-Type", upload.ContentType)
	req.ContentLength = upload.Size
	recorder := &contestBatchResponseCapture{}
	s.processContestBatchPreparation(recorder, req, upload)
	if ctx.Err() != nil {
		return
	}
	if recorder.status >= 200 && recorder.status < 300 {
		return
	}
	failure := contestBatchPreparationFailure(recorder)
	s.failContestBatchPreparation(upload, failure.Code, failure.Message, failure.Details)
}

func contestBatchPreparationFailure(recorder *contestBatchResponseCapture) judge.ContestBatchPreparationError {
	var payload struct {
		Error *httpx.Error `json:"error"`
	}
	if json.Unmarshal([]byte(recorder.body.String()), &payload) == nil && payload.Error != nil {
		return judge.ContestBatchPreparationError{Code: payload.Error.Code, Message: payload.Error.Message, Details: payload.Error.Details}
	}
	return judge.ContestBatchPreparationError{Code: "preparation_failed", Message: "contest batch preparation failed"}
}

func (s *Server) failContestBatchPreparation(upload judge.ContestBatchUpload, code, message string, details any) {
	if code == "" {
		code = "preparation_failed"
	}
	if message == "" {
		message = "contest batch preparation failed"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.judgeService.FailContestBatchPreparation(ctx, upload, judge.ContestBatchPreparationError{Code: code, Message: message, Details: details}); err != nil {
		slog.Error("contest batch preparation failure update failed", "batchId", upload.ID, "code", code, "error", err)
	}
}
