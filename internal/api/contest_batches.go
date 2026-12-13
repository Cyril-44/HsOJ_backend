package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/contestarchive"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func (s *Server) contestBatchLimits() config.ContestBatchConfig {
	return s.cfg.ContestBatch
}

func (s *Server) contestBatchMultipartLimit() int64 {
	return s.contestBatchLimits().MultipartLimitBytes()
}

func (s *Server) contestArchiveLimits() contestarchive.Limits {
	limits := s.contestBatchLimits()
	return contestarchive.Limits{
		MaxZIPBytes:    limits.MaxUploadBytes,
		MaxSourceBytes: limits.MaxSingleSourceBytes,
		MaxSources:     limits.MaxSources,
	}
}

func formatByteLimit(n int64) string {
	switch {
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%d GiB", n>>30)
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}

func closeTempImportFiles(files []*tempImportFile) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

func spoolContestBatchTempFile(src io.Reader, limit int64) (*tempImportFile, bool, error) {
	tmp, err := os.CreateTemp("", "hsoj-batch-*")
	if err != nil {
		return nil, false, err
	}
	out := &tempImportFile{File: tmp}
	n, copyErr := io.Copy(tmp, io.LimitReader(src, limit+1))
	if copyErr != nil {
		_ = out.Close()
		return nil, false, copyErr
	}
	if n > limit {
		_ = out.Close()
		return nil, true, nil
	}
	if _, seekErr := tmp.Seek(0, io.SeekStart); seekErr != nil {
		_ = out.Close()
		return nil, false, seekErr
	}
	out.Bytes = n
	return out, false, nil
}

// requireContestBatchTarget runs ahead of idempotency's bounded body read so
// callers without the current contest capability cannot upload a large body.
func (s *Server) requireContestBatchTarget(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, _ := s.auth.ContextUser(r.Context())
		contestID, ok := contestBatchPathID(w, r, "contestId")
		if !ok {
			return
		}
		if _, err := s.teamService.ContestBatchTarget(actor.ID, contestID, time.Now().UTC()); err != nil {
			s.writeContestBatchAccessError(w, r, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// trackContestBatchIngress sits outside withIdempotency, whose fingerprint
// read otherwise consumes the whole body before the batch parser can report
// receive progress. The parser reuses this one wrapper.
func (s *Server) trackContestBatchIngress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := s.auth.ContextUser(r.Context())
		if ok {
			mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			limit := s.contestBatchMultipartLimit()
			if mediaType == "application/json" {
				limit = min(limit, s.cfg.ContestBatch.MaxMetadataBytes)
			}
			if r.ContentLength > limit {
				httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "contest batch upload exceeds the size limit", nil)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			uploadID, progress := uploadProgressID(w, r)
			if r.URL.Query().Has("uploadId") && !progress {
				return
			}
			release, accepted := s.acquireUploadIngress(w, r)
			if !accepted {
				return
			}
			defer release()
			if progress && mediaType != "application/json" {
				s.trackUploadReceiving(r, actor.ID, uploadID)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) contestBatches(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID, ok := contestBatchPathID(w, r, "contestId")
	if !ok {
		return
	}
	_, access, err := s.teamService.ContestBatchReadTarget(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	page, pageSize := parsePageParams(r, 20, 100)
	items, total, err := s.judgeService.ContestBatches(r.Context(), actor.ID, contestID, access.Manage, page, pageSize)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "pageSize": pageSize, "maxUploadBytes": s.contestBatchLimits().MaxUploadBytes})
}

func (s *Server) contestBatch(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID, ok := contestBatchPathID(w, r, "contestId")
	if !ok {
		return
	}
	batchID, ok := contestBatchPathID(w, r, "batchId")
	if !ok {
		return
	}
	_, access, err := s.teamService.ContestBatchReadTarget(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	opts, ok := batchReadOptions(w, r, "standings")
	if !ok {
		return
	}
	view, err := s.judgeService.ContestBatch(r.Context(), actor.ID, contestID, batchID, access.Manage, opts)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) renameContestBatch(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID, ok := contestBatchPathID(w, r, "contestId")
	if !ok {
		return
	}
	batchID, ok := contestBatchPathID(w, r, "batchId")
	if !ok {
		return
	}
	_, access, err := s.teamService.ContestBatchReadTarget(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var req struct {
		Name *string `json:"name"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF || req.Name == nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest batch rename payload", nil)
		return
	}
	view, err := s.judgeService.RenameContestBatch(r.Context(), actor.ID, contestID, batchID, *req.Name, access.Manage)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) terminateContestBatch(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID, ok := contestBatchPathID(w, r, "contestId")
	if !ok {
		return
	}
	batchID, ok := contestBatchPathID(w, r, "batchId")
	if !ok {
		return
	}
	_, access, err := s.teamService.ContestBatchReadTarget(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "a non-empty reason is required", nil)
		return
	}
	view, err := s.judgeService.TerminateContestBatch(r.Context(), actor.ID, contestID, batchID, access.Manage, strings.TrimSpace(input.Reason))
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) processContestBatchPreparation(w http.ResponseWriter, r *http.Request, upload judge.ContestBatchUpload) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID := upload.ContestID
	progress := false
	uploadID := uuid.Nil
	contest, err := s.teamService.ContestBatchTarget(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeContestBatchAccessError(w, r, err)
		return
	}
	if contest.ConfigRevision != upload.ConfigRevision {
		s.writeContestBatchError(w, r, teamModel.ErrContestConfigConflict)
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

	labelToProblem := make(map[string]string, len(contest.Problems))
	problems := make(map[string]problem.ProblemDetail, len(contest.Problems))
	testdata := make(map[string]problem.TestDataRevision, len(contest.Problems))
	specs := make([]contestarchive.ProblemSpec, 0, len(contest.Problems))
	for _, item := range contest.Problems {
		labelToProblem[item.Label] = item.ProblemSlug
		var aliases []string
		if access.Manage || !s.problemService.ExplicitlyDenied(actor.ID, item.ProblemSlug) {
			problemSnapshot, testdataSnapshot, snapshotErr := s.problemService.SystemPublishedInputs(item.ProblemSlug)
			if snapshotErr == nil {
				problems[item.Label] = problemSnapshot
				testdata[item.Label] = testdataSnapshot
				if fileIO := problem.ProjectSubmissionConfig(problemSnapshot.CurrentRevision.TypeConfig).FileIO; fileIO != nil {
					for _, rawName := range []string{fileIO.Input, fileIO.Output} {
						stem := strings.TrimSpace(strings.TrimSuffix(rawName, path.Ext(rawName)))
						if stem != "" {
							aliases = append(aliases, stem)
						}
					}
				}
			}
		}
		aliases = append(aliases, item.ProblemSlug)
		specs = append(specs, contestarchive.ProblemSpec{Label: item.Label, Aliases: aliases})
	}
	parsed, size, ok := s.parseContestBatchRequest(w, r, actor.ID, contestID, uploadID, progress, specs)
	if !ok {
		return
	}
	sources := parsed.Sources
	for _, source := range sources {
		if _, exists := problems[source.Label]; exists {
			continue
		}
		if !access.Manage && s.problemService.ExplicitlyDenied(actor.ID, labelToProblem[source.Label]) {
			httpx.Fail(w, r, http.StatusForbidden, "forbidden", "problem permission denied", nil)
			return
		}
		problemSnapshot, testdataSnapshot, snapshotErr := s.problemService.SystemPublishedInputs(labelToProblem[source.Label])
		if snapshotErr != nil {
			if errors.Is(snapshotErr, problem.ErrNotFound) {
				snapshotErr = judge.ErrTestdataUnpublished
			}
			s.writeContestBatchError(w, r, snapshotErr)
			return
		}
		problems[source.Label] = problemSnapshot
		testdata[source.Label] = testdataSnapshot
	}
	resolved := make([]judge.ContestBatchSource, 0, len(sources))
	for _, source := range sources {
		resolved = append(resolved, judge.ContestBatchSource{
			Contestant: source.Contestant, Label: source.Label, Code: source.Code,
			Problem: problems[source.Label], Testdata: testdata[source.Label],
		})
	}
	skipped := make([]judge.ContestBatchSkip, 0, len(parsed.Skipped))
	for _, item := range parsed.Skipped {
		skipped = append(skipped, judge.ContestBatchSkip{Path: item.Path, Reason: item.Reason})
	}
	configVersion := contest.ConfigRevision
	revalidate := func() error {
		current, gateErr := s.teamService.ContestBatchTarget(actor.ID, contestID, time.Now().UTC())
		if gateErr != nil {
			return gateErr
		}
		if current.ConfigRevision != configVersion || !sameContestProblemLabels(contest.Problems, current.Problems, sources) {
			return teamModel.ErrContestConfigConflict
		}
		currentAccess, accessErr := s.teamService.ContestAccess(actor.ID, contestID, time.Now().UTC())
		if accessErr != nil || !currentAccess.BatchTest {
			if accessErr != nil {
				return accessErr
			}
			return teamModel.ErrForbidden
		}
		if !currentAccess.Manage {
			checked := make(map[string]bool)
			for _, source := range sources {
				if checked[source.Label] {
					continue
				}
				checked[source.Label] = true
				if s.problemService.ExplicitlyDenied(actor.ID, labelToProblem[source.Label]) {
					return teamModel.ErrForbidden
				}
			}
		}
		return nil
	}
	s.publishUploadPhase(r, actor.ID, uploadID, progress, "committing", 1, 1, size, size)
	problemLabels := make([]string, 0, len(contest.Problems))
	for _, item := range contest.Problems {
		problemLabels = append(problemLabels, item.Label)
	}
	view, err := s.judgeService.FinalizeContestBatch(r.Context(), upload, resolved, skipped, problemLabels, revalidate)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, view)
}

func writeArchiveParseRejection(w http.ResponseWriter, r *http.Request, contestID, actorID uuid.UUID, err error) {
	if errors.Is(err, contestarchive.ErrBatchSourceLimit) {
		httpx.Fail(w, r, http.StatusBadRequest, "contest_batch_source_limit", "contest batch sources exceed the total size limit", nil)
		return
	}
	slog.Warn("contest batch archive rejected", "contestId", contestID, "userId", actorID, "error", err)
	details := map[string]any{}
	var parseErr *contestarchive.ParseError
	if errors.As(err, &parseErr) {
		if parseErr.Reason != "" {
			details["reason"] = parseErr.Reason
		}
		if parseErr.Path != "" {
			details["path"] = parseErr.Path
		}
		if len(parseErr.Expected) > 0 {
			details["expected"] = parseErr.Expected
		}
	}
	httpx.Fail(w, r, http.StatusBadRequest, "invalid_contest_archive", err.Error(), details)
}

func contestBatchSourceBytes(result contestarchive.Result) int64 {
	var total int64
	for _, source := range result.Sources {
		total += int64(len(source.Code))
	}
	return total
}

type contestBatchManifestGroup struct {
	Kind  string   `json:"kind"`
	Paths []string `json:"paths"`
	URL   string   `json:"url"`
	Name  string   `json:"name"`
}

type contestBatchManifest struct {
	Groups []contestBatchManifestGroup `json:"groups"`
}

func (s *Server) parseContestBatchRequest(w http.ResponseWriter, r *http.Request, actorID, contestID, uploadID uuid.UUID, progress bool, specs []contestarchive.ProblemSpec) (contestarchive.Result, int64, bool) {
	limits := s.contestBatchLimits()
	archiveLimits := s.contestArchiveLimits()
	limitLabel := formatByteLimit(limits.MaxUploadBytes)

	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind == "application/json" {
		rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limits.MaxMetadataBytes))
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a valid url or fileId for contest ZIP import", nil)
			return contestarchive.Result{}, 0, false
		}
		var multi struct {
			URLs []string `json:"urls"`
		}
		if json.Unmarshal(rawBody, &multi) == nil && len(multi.URLs) > 0 {
			if len(multi.URLs) > limits.MaxArchiveURLs {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("at most %d archive URLs may be combined", limits.MaxArchiveURLs), nil)
				return contestarchive.Result{}, 0, false
			}
			results := make([]contestarchive.Result, 0, len(multi.URLs))
			remainingSourceBytes := limits.MaxSourceBytes
			var totalSize int64
			for idx, rawURL := range multi.URLs {
				trimmed := strings.TrimSpace(rawURL)
				if trimmed == "" {
					httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide non-empty archive URLs", nil)
					return contestarchive.Result{}, 0, false
				}
				publishContestBatchProgress(r, judge.ContestBatchPreparation{Phase: "downloading", FileIndex: idx + 1, FileCount: len(multi.URLs)})
				fetched, fetchErr := s.fetchContestBatchImport(r.Context(), trimmed, "", limits.MaxUploadBytes-totalSize, s.contestBatchImportObserver(r, actorID, uploadID, progress, idx+1, len(multi.URLs)))
				if fetchErr != nil {
					var imp *importError
					if errors.As(fetchErr, &imp) {
						httpx.Fail(w, r, imp.status, imp.code, imp.message, imp.details)
					} else {
						httpx.Fail(w, r, http.StatusBadGateway, "import_failed", "contest ZIP import failed", nil)
					}
					return contestarchive.Result{}, 0, false
				}
				publishContestBatchProgress(r, judge.ContestBatchPreparation{Phase: "parsing"})
				if fetched.Bytes == 0 || fetched.Bytes > limits.MaxUploadBytes {
					_ = fetched.Close()
					httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("contest ZIP archive must be non-empty and within %s", limitLabel), nil)
					return contestarchive.Result{}, 0, false
				}
				totalSize += fetched.Bytes
				if totalSize > limits.MaxUploadBytes {
					_ = fetched.Close()
					httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("combined contest archives exceed the %s limit", limitLabel), nil)
					return contestarchive.Result{}, 0, false
				}
				partResult, parseErr := contestarchive.ParseProblemsWithLimits(fetched.File, fetched.Bytes, specs, remainingSourceBytes, archiveLimits)
				_ = fetched.Close()
				if parseErr != nil {
					writeArchiveParseRejection(w, r, contestID, actorID, parseErr)
					return contestarchive.Result{}, 0, false
				}
				remainingSourceBytes -= contestBatchSourceBytes(partResult)
				results = append(results, partResult)
			}
			s.publishUploadPhase(r, actorID, uploadID, progress, "saving", 1, 1, totalSize, totalSize)
			merged, mergeErr := contestarchive.MergeResultsWithLimits(results, specs, limits.MaxSourceBytes, archiveLimits)
			if mergeErr != nil {
				writeArchiveParseRejection(w, r, contestID, actorID, mergeErr)
				return contestarchive.Result{}, 0, false
			}
			return merged, totalSize, true
		}
		r.Body = io.NopCloser(bytes.NewReader(rawBody))
		archive, ok := s.readContestBatchArchiveFile(w, r, actorID, uploadID, progress)
		if !ok {
			return contestarchive.Result{}, 0, false
		}
		defer archive.Close()
		size := archive.Bytes
		s.publishUploadPhase(r, actorID, uploadID, progress, "saving", 1, 1, size, size)
		parsed, err := contestarchive.ParseProblemsWithLimits(archive.File, size, specs, limits.MaxSourceBytes, archiveLimits)
		if err != nil {
			writeArchiveParseRejection(w, r, contestID, actorID, err)
			return contestarchive.Result{}, 0, false
		}
		return parsed, size, true
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.contestBatchMultipartLimit())
	var progressBody *receivingBody
	if progress {
		progressBody = s.trackUploadReceiving(r, actorID, uploadID)
	}
	reader, err := r.MultipartReader()
	if err != nil {
		slog.Warn("contest batch multipart reader failed", "userId", actorID, "contentType", r.Header.Get("Content-Type"), "error", err)
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a ZIP archive or batch manifest in multipart upload", nil)
		return contestarchive.Result{}, 0, false
	}

	var manifest *contestBatchManifest
	var single *tempImportFile
	var archives []*tempImportFile
	defer func() {
		if single != nil {
			_ = single.Close()
		}
		closeTempImportFiles(archives)
	}()
	var looseFiles [][]byte
	var totalBytes int64
	for {
		part, nextErr := reader.NextPart()
		if errors.Is(nextErr, io.EOF) {
			if progressBody != nil {
				progressBody.finish()
			}
			break
		}
		if nextErr != nil {
			slog.Warn("contest batch multipart part failed", "userId", actorID, "error", nextErr)
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest source upload", nil)
			return contestarchive.Result{}, 0, false
		}
		formName := part.FormName()
		switch formName {
		case "manifest":
			if manifest != nil {
				_ = part.Close()
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide at most one manifest field", nil)
				return contestarchive.Result{}, 0, false
			}
			rawManifest, readErr := io.ReadAll(io.LimitReader(part, limits.MaxManifestBytes+1))
			_ = part.Close()
			if readErr != nil || len(rawManifest) == 0 || int64(len(rawManifest)) > limits.MaxManifestBytes {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest batch manifest", nil)
				return contestarchive.Result{}, 0, false
			}
			var decoded contestBatchManifest
			dec := json.NewDecoder(bytes.NewReader(rawManifest))
			dec.DisallowUnknownFields()
			if dec.Decode(&decoded) != nil || dec.Decode(new(any)) != io.EOF || len(decoded.Groups) == 0 || len(decoded.Groups) > limits.MaxManifestGroups {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest batch manifest", nil)
				return contestarchive.Result{}, 0, false
			}
			manifest = &decoded
		case "file", "archive":
			if formName == "archive" && len(archives) >= limits.MaxManifestGroups {
				_ = part.Close()
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "too many contest archive parts", nil)
				return contestarchive.Result{}, 0, false
			}
			remainingUpload := limits.MaxUploadBytes - totalBytes
			tmp, overflow, spoolErr := spoolContestBatchTempFile(part, remainingUpload)
			_ = part.Close()
			if spoolErr != nil {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest source upload", nil)
				return contestarchive.Result{}, 0, false
			}
			if overflow {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("contest upload exceeds the %s limit", limitLabel), nil)
				return contestarchive.Result{}, 0, false
			}
			totalBytes += tmp.Bytes
			if formName == "file" {
				if single != nil {
					_ = tmp.Close()
					httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide exactly one file field", nil)
					return contestarchive.Result{}, 0, false
				}
				single = tmp
			} else {
				archives = append(archives, tmp)
			}
		case "loose":
			remainingUpload := limits.MaxUploadBytes - totalBytes
			// Keep only the length sentinel for an oversized loose source. The
			// parser will log its path as skipped, but every byte still counts.
			data, readErr := io.ReadAll(io.LimitReader(part, min(remainingUpload, limits.MaxSingleSourceBytes)+1))
			n := int64(len(data))
			if readErr == nil && n > limits.MaxSingleSourceBytes {
				var extra int64
				extra, readErr = io.Copy(io.Discard, io.LimitReader(part, remainingUpload-n+1))
				n += extra
			}
			_ = part.Close()
			if readErr != nil || n > remainingUpload {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("contest upload exceeds the %s limit", limitLabel), nil)
				return contestarchive.Result{}, 0, false
			}
			totalBytes += n
			looseFiles = append(looseFiles, data)
		default:
			_ = part.Close()
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "unexpected multipart field", nil)
			return contestarchive.Result{}, 0, false
		}
	}

	if manifest == nil {
		if len(archives) > 0 || len(looseFiles) > 0 || single == nil || single.Bytes == 0 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a non-empty ZIP archive in multipart field file", nil)
			return contestarchive.Result{}, 0, false
		}
		archive := single
		size := archive.Bytes
		s.publishUploadPhase(r, actorID, uploadID, progress, "saving", 1, 1, size, size)
		parsed, parseErr := contestarchive.ParseProblemsWithLimits(archive.File, size, specs, limits.MaxSourceBytes, archiveLimits)
		if parseErr != nil {
			writeArchiveParseRejection(w, r, contestID, actorID, parseErr)
			return contestarchive.Result{}, 0, false
		}
		return parsed, size, true
	}

	if single != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "do not mix legacy file field with manifest", nil)
		return contestarchive.Result{}, 0, false
	}
	results := make([]contestarchive.Result, 0, len(manifest.Groups))
	remainingSourceBytes := limits.MaxSourceBytes
	archiveIdx, looseIdx, linkCount := 0, 0, 0
	for _, g := range manifest.Groups {
		if g.Kind == "link" {
			linkCount++
		}
	}
	if linkCount > limits.MaxArchiveURLs {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("at most %d archive URLs may be combined", limits.MaxArchiveURLs), nil)
		return contestarchive.Result{}, 0, false
	}
	seenLinks := 0
	for _, group := range manifest.Groups {
		switch group.Kind {
		case "zip":
			if archiveIdx >= len(archives) || archives[archiveIdx].Bytes == 0 {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "missing or empty archive part in batch upload", nil)
				return contestarchive.Result{}, 0, false
			}
			raw := archives[archiveIdx]
			archiveIdx++
			partResult, parseErr := contestarchive.ParseProblemsWithLimits(raw.File, raw.Bytes, specs, remainingSourceBytes, archiveLimits)
			if parseErr != nil {
				writeArchiveParseRejection(w, r, contestID, actorID, parseErr)
				return contestarchive.Result{}, 0, false
			}
			remainingSourceBytes -= contestBatchSourceBytes(partResult)
			results = append(results, partResult)
		case "loose":
			if len(group.Paths) == 0 || looseIdx+len(group.Paths) > len(looseFiles) {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "loose file paths do not match uploaded parts", nil)
				return contestarchive.Result{}, 0, false
			}
			entries := make([]contestarchive.LooseEntry, len(group.Paths))
			for i, relPath := range group.Paths {
				entries[i] = contestarchive.LooseEntry{Path: relPath, Data: looseFiles[looseIdx+i]}
			}
			looseIdx += len(group.Paths)
			partResult, parseErr := contestarchive.ParseEntriesWithLimits(entries, specs, remainingSourceBytes, archiveLimits)
			if parseErr != nil {
				writeArchiveParseRejection(w, r, contestID, actorID, parseErr)
				return contestarchive.Result{}, 0, false
			}
			remainingSourceBytes -= contestBatchSourceBytes(partResult)
			results = append(results, partResult)
		case "link":
			seenLinks++
			rawURL := strings.TrimSpace(group.URL)
			if rawURL == "" {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide non-empty archive URL in manifest", nil)
				return contestarchive.Result{}, 0, false
			}
			publishContestBatchProgress(r, judge.ContestBatchPreparation{Phase: "downloading", FileIndex: seenLinks, FileCount: linkCount})
			fetched, fetchErr := s.fetchContestBatchImport(r.Context(), rawURL, group.Name, limits.MaxUploadBytes-totalBytes, s.contestBatchImportObserver(r, actorID, uploadID, progress, seenLinks, linkCount))
			if fetchErr != nil {
				var imp *importError
				if errors.As(fetchErr, &imp) {
					httpx.Fail(w, r, imp.status, imp.code, imp.message, imp.details)
				} else {
					httpx.Fail(w, r, http.StatusBadGateway, "import_failed", "contest ZIP import failed", nil)
				}
				return contestarchive.Result{}, 0, false
			}
			publishContestBatchProgress(r, judge.ContestBatchPreparation{Phase: "parsing"})
			if fetched.Bytes == 0 || fetched.Bytes > limits.MaxUploadBytes {
				_ = fetched.Close()
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("contest ZIP archive must be non-empty and within %s", limitLabel), nil)
				return contestarchive.Result{}, 0, false
			}
			totalBytes += fetched.Bytes
			if totalBytes > limits.MaxUploadBytes {
				_ = fetched.Close()
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("combined contest uploads exceed the %s limit", limitLabel), nil)
				return contestarchive.Result{}, 0, false
			}
			partResult, parseErr := contestarchive.ParseProblemsWithLimits(fetched.File, fetched.Bytes, specs, remainingSourceBytes, archiveLimits)
			_ = fetched.Close()
			if parseErr != nil {
				writeArchiveParseRejection(w, r, contestID, actorID, parseErr)
				return contestarchive.Result{}, 0, false
			}
			remainingSourceBytes -= contestBatchSourceBytes(partResult)
			results = append(results, partResult)
		default:
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "unsupported manifest group kind", nil)
			return contestarchive.Result{}, 0, false
		}
	}
	if archiveIdx != len(archives) || looseIdx != len(looseFiles) {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "uploaded multipart parts do not match manifest", nil)
		return contestarchive.Result{}, 0, false
	}
	s.publishUploadPhase(r, actorID, uploadID, progress, "saving", 1, 1, totalBytes, totalBytes)
	merged, mergeErr := contestarchive.MergeResultsWithLimits(results, specs, limits.MaxSourceBytes, archiveLimits)
	if mergeErr != nil {
		writeArchiveParseRejection(w, r, contestID, actorID, mergeErr)
		return contestarchive.Result{}, 0, false
	}
	return merged, totalBytes, true
}

func (s *Server) readContestBatchArchiveFile(w http.ResponseWriter, r *http.Request, actorID, uploadID uuid.UUID, progress bool) (*tempImportFile, bool) {
	limits := s.contestBatchLimits()
	limitLabel := formatByteLimit(limits.MaxUploadBytes)

	r.Body = http.MaxBytesReader(w, r.Body, limits.MaxMetadataBytes)
	var input struct {
		URL    string `json:"url"`
		Name   string `json:"name"`
		FileID string `json:"fileId"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a valid url or fileId for contest ZIP import", nil)
		return nil, false
	}
	rawURL := strings.TrimSpace(input.URL)
	rawFileID := strings.TrimSpace(input.FileID)
	if (rawURL == "") == (rawFileID == "") {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide either url or fileId", nil)
		return nil, false
	}
	if rawFileID != "" {
		fid, err := uuid.Parse(rawFileID)
		if err != nil || fid == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid fileId", nil)
			return nil, false
		}
		record, err := s.downloadableFile(actorID, fid.String())
		if err != nil {
			s.writeStorageError(w, r, err)
			return nil, false
		}
		if record.Size > limits.MaxUploadBytes {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("contest ZIP archive exceeds the %s limit", limitLabel), nil)
			return nil, false
		}
		reader, err := s.storageService.OpenRecord(r.Context(), record, -1, -1)
		if err != nil {
			s.writeStorageError(w, r, err)
			return nil, false
		}
		tmp, overflow, spoolErr := spoolContestBatchTempFile(reader, limits.MaxUploadBytes)
		_ = reader.Close()
		if spoolErr != nil {
			s.writeStorageError(w, r, spoolErr)
			return nil, false
		}
		if overflow || tmp.Bytes == 0 {
			_ = tmp.Close()
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("contest ZIP archive must be non-empty and within %s", limitLabel), nil)
			return nil, false
		}
		return tmp, true
	}
	publishContestBatchProgress(r, judge.ContestBatchPreparation{Phase: "downloading", FileIndex: 1, FileCount: 1})
	fetched, err := s.fetchContestBatchImport(r.Context(), rawURL, input.Name, limits.MaxUploadBytes, s.contestBatchImportObserver(r, actorID, uploadID, progress, 1, 1))
	if err != nil {
		var imp *importError
		if errors.As(err, &imp) {
			httpx.Fail(w, r, imp.status, imp.code, imp.message, imp.details)
		} else {
			httpx.Fail(w, r, http.StatusBadGateway, "import_failed", "contest ZIP import failed", nil)
		}
		return nil, false
	}
	publishContestBatchProgress(r, judge.ContestBatchPreparation{Phase: "parsing"})
	if fetched.Bytes == 0 || fetched.Bytes > limits.MaxUploadBytes {
		_ = fetched.Close()
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", fmt.Sprintf("contest ZIP archive must be non-empty and within %s", limitLabel), nil)
		return nil, false
	}
	return fetched, true
}

func sameContestProblemLabels(before, after []teamModel.ContestProblem, sources []contestarchive.Source) bool {
	current := make(map[string]string, len(after))
	for _, item := range after {
		current[item.Label] = item.ProblemSlug
	}
	for _, source := range sources {
		var oldSlug string
		for _, item := range before {
			if item.Label == source.Label {
				oldSlug = item.ProblemSlug
				break
			}
		}
		if oldSlug == "" || current[source.Label] != oldSlug {
			return false
		}
	}
	return true
}

func contestBatchPathID(w http.ResponseWriter, r *http.Request, key string) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, key))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid "+key, nil)
		return uuid.Nil, false
	}
	return id, true
}

func (s *Server) writeContestBatchAccessError(w http.ResponseWriter, r *http.Request, err error) {
	s.writeContestBatchError(w, r, err)
}

func (s *Server) writeContestBatchError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, teamModel.ErrForbidden):
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "contest batch-test permission required", nil)
	case errors.Is(err, teamModel.ErrContestConfigConflict), errors.Is(err, judge.ErrContestBatchConflict):
		httpx.Fail(w, r, http.StatusConflict, "revision_conflict", "contest problems changed; reload and retry", nil)
	case errors.Is(err, judge.ErrContestBatchNotActive):
		httpx.Fail(w, r, http.StatusConflict, "contest_batch_not_active", "contest batch is not active", nil)
	case errors.Is(err, judge.ErrContestBatchUnsupported):
		httpx.Fail(w, r, http.StatusBadRequest, "unsupported_contest_batch", "contest batch does not support one or more linked problems", nil)
	case errors.Is(err, judge.ErrUnsupportedLanguage):
		httpx.Fail(w, r, http.StatusBadRequest, "unsupported_language", "language not supported by this problem", nil)
	case errors.Is(err, judge.ErrInvalidSubmission):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest batch request", nil)
	case errors.Is(err, judge.ErrJudgeConfigInvalid):
		httpx.Fail(w, r, http.StatusBadRequest, "judge_config_invalid", "contest problem judge configuration is invalid", nil)
	case errors.Is(err, judge.ErrTestdataUnpublished):
		httpx.Fail(w, r, http.StatusBadRequest, "testdata_unpublished", "contest problem has no published test data", nil)
	case errors.Is(err, judge.ErrContestBatchQueueFull), errors.Is(err, judge.ErrContestBatchLimit):
		httpx.Fail(w, r, http.StatusTooManyRequests, "contest_batch_queue_full", "contest batch queue is full", nil)
	case errors.Is(err, judge.ErrContestBatchCaseLimit):
		httpx.Fail(w, r, http.StatusBadRequest, "contest_batch_case_limit", "contest batch exceeds the case limit", nil)
	case errors.Is(err, judge.ErrContestBatchSourceLimit):
		httpx.Fail(w, r, http.StatusBadRequest, "contest_batch_source_limit", "contest batch source exceeds the size limit", nil)
	case errors.Is(err, teamModel.ErrContestNotFound), errors.Is(err, judge.ErrSubmissionNotFound), errors.Is(err, problem.ErrNotFound):
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest batch not found", nil)
	case errors.Is(err, judge.ErrSubmissionForbidden):
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "contest batch permission changed", nil)
	case errors.Is(err, judge.ErrJudgeUnavailable):
		httpx.Fail(w, r, http.StatusServiceUnavailable, "judge_unavailable", "judge queue is unavailable", nil)
	default:
		s.writeTeamError(w, r, err)
	}
}
