package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/contestarchive"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

const contestBatchMultipartLimit = contestarchive.MaxZIPBytes + (1 << 20)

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
			uploadID, progress := uploadProgressID(w, r)
			if r.URL.Query().Has("uploadId") && !progress {
				return
			}
			release, accepted := s.acquireUploadIngress(w, r)
			if !accepted {
				return
			}
			defer release()
			if progress {
				mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if mediaType != "application/json" {
					s.trackUploadReceiving(r, actor.ID, uploadID)
				}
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
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "pageSize": pageSize, "maxUploadBytes": contestarchive.MaxZIPBytes})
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
	after := int64(0)
	if raw := r.URL.Query().Get("after"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "after must be a non-negative cursor", nil)
			return
		}
		after = parsed
	}
	opts, ok := batchReadOptions(w, r, "standings")
	if !ok {
		return
	}
	view, err := s.judgeService.ContestBatch(r.Context(), actor.ID, contestID, batchID, after, access.Manage, opts)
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
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind == "application/json" {
		rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a valid url or fileId for contest ZIP import", nil)
			return contestarchive.Result{}, 0, false
		}
		var multi struct {
			URLs []string `json:"urls"`
		}
		if json.Unmarshal(rawBody, &multi) == nil && len(multi.URLs) > 0 {
			if len(multi.URLs) > 16 {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "at most 16 archive URLs may be combined", nil)
				return contestarchive.Result{}, 0, false
			}
			results := make([]contestarchive.Result, 0, len(multi.URLs))
			remainingSourceBytes := contestarchive.MaxZIPBytes
			var totalSize int64
			for idx, rawURL := range multi.URLs {
				trimmed := strings.TrimSpace(rawURL)
				if trimmed == "" {
					httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide non-empty archive URLs", nil)
					return contestarchive.Result{}, 0, false
				}
				publishContestBatchProgress(r, judge.ContestBatchPreparation{Phase: "downloading", FileIndex: idx + 1, FileCount: len(multi.URLs)})
				fetched, fetchErr := s.fetchContestBatchImport(r.Context(), trimmed, "", s.contestBatchImportObserver(r, actorID, uploadID, progress, idx+1, len(multi.URLs)))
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
				if len(fetched.Content) == 0 || int64(len(fetched.Content)) > contestarchive.MaxZIPBytes {
					httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest ZIP archive must be non-empty and within 32 MiB", nil)
					return contestarchive.Result{}, 0, false
				}
				totalSize += int64(len(fetched.Content))
				if totalSize > contestarchive.MaxZIPBytes {
					httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "combined contest archives exceed the 32 MiB limit", nil)
					return contestarchive.Result{}, 0, false
				}
				partResult, parseErr := contestarchive.ParseProblemsWithBudget(strings.NewReader(fetched.Content), int64(len(fetched.Content)), specs, remainingSourceBytes)
				if parseErr != nil {
					writeArchiveParseRejection(w, r, contestID, actorID, parseErr)
					return contestarchive.Result{}, 0, false
				}
				remainingSourceBytes -= contestBatchSourceBytes(partResult)
				results = append(results, partResult)
			}
			s.publishUploadPhase(r, actorID, uploadID, progress, "saving", 1, 1, totalSize, totalSize)
			merged, mergeErr := contestarchive.MergeResultsWithBudget(results, specs, contestarchive.MaxZIPBytes)
			if mergeErr != nil {
				writeArchiveParseRejection(w, r, contestID, actorID, mergeErr)
				return contestarchive.Result{}, 0, false
			}
			return merged, totalSize, true
		}
		r.Body = io.NopCloser(bytes.NewReader(rawBody))
		archive, ok := s.readContestBatchArchive(w, r, actorID, uploadID, progress)
		if !ok {
			return contestarchive.Result{}, 0, false
		}
		size := int64(len(archive))
		s.publishUploadPhase(r, actorID, uploadID, progress, "saving", 1, 1, size, size)
		parsed, err := contestarchive.ParseProblemsWithBudget(bytes.NewReader(archive), size, specs, contestarchive.MaxZIPBytes)
		if err != nil {
			writeArchiveParseRejection(w, r, contestID, actorID, err)
			return contestarchive.Result{}, 0, false
		}
		return parsed, size, true
	}

	r.Body = http.MaxBytesReader(w, r.Body, contestBatchMultipartLimit)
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
	var legacyFiles [][]byte
	var archives [][]byte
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
			rawManifest, readErr := io.ReadAll(io.LimitReader(part, (1<<20)+1))
			_ = part.Close()
			if readErr != nil || len(rawManifest) == 0 || len(rawManifest) > (1<<20) {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest batch manifest", nil)
				return contestarchive.Result{}, 0, false
			}
			var decoded contestBatchManifest
			dec := json.NewDecoder(bytes.NewReader(rawManifest))
			dec.DisallowUnknownFields()
			if dec.Decode(&decoded) != nil || dec.Decode(new(any)) != io.EOF || len(decoded.Groups) == 0 || len(decoded.Groups) > 64 {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest batch manifest", nil)
				return contestarchive.Result{}, 0, false
			}
			manifest = &decoded
		case "file", "archive", "loose":
			limit := contestarchive.MaxZIPBytes
			data, readErr := io.ReadAll(io.LimitReader(part, limit+1))
			_ = part.Close()
			if readErr != nil || int64(len(data)) > limit {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest upload exceeds the 32 MiB limit", nil)
				return contestarchive.Result{}, 0, false
			}
			totalBytes += int64(len(data))
			if totalBytes > contestarchive.MaxZIPBytes {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest upload exceeds the 32 MiB limit", nil)
				return contestarchive.Result{}, 0, false
			}
			if formName == "file" {
				legacyFiles = append(legacyFiles, data)
			} else if formName == "archive" {
				archives = append(archives, data)
			} else {
				looseFiles = append(looseFiles, data)
			}
		default:
			_ = part.Close()
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "unexpected multipart field", nil)
			return contestarchive.Result{}, 0, false
		}
	}

	if manifest == nil {
		if len(archives) > 0 || len(looseFiles) > 0 || len(legacyFiles) != 1 || len(legacyFiles[0]) == 0 {
			if len(legacyFiles) > 1 {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide exactly one file field", nil)
			} else {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a non-empty ZIP archive in multipart field file", nil)
			}
			return contestarchive.Result{}, 0, false
		}
		archive := legacyFiles[0]
		size := int64(len(archive))
		s.publishUploadPhase(r, actorID, uploadID, progress, "saving", 1, 1, size, size)
		parsed, parseErr := contestarchive.ParseProblemsWithBudget(bytes.NewReader(archive), size, specs, contestarchive.MaxZIPBytes)
		if parseErr != nil {
			writeArchiveParseRejection(w, r, contestID, actorID, parseErr)
			return contestarchive.Result{}, 0, false
		}
		return parsed, size, true
	}

	if len(legacyFiles) > 0 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "do not mix legacy file field with manifest", nil)
		return contestarchive.Result{}, 0, false
	}
	results := make([]contestarchive.Result, 0, len(manifest.Groups))
	remainingSourceBytes := contestarchive.MaxZIPBytes
	archiveIdx, looseIdx, linkCount := 0, 0, 0
	for _, g := range manifest.Groups {
		if g.Kind == "link" {
			linkCount++
		}
	}
	if linkCount > 16 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "at most 16 archive URLs may be combined", nil)
		return contestarchive.Result{}, 0, false
	}
	seenLinks := 0
	for _, group := range manifest.Groups {
		switch group.Kind {
		case "zip":
			if archiveIdx >= len(archives) || len(archives[archiveIdx]) == 0 {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "missing or empty archive part in batch upload", nil)
				return contestarchive.Result{}, 0, false
			}
			raw := archives[archiveIdx]
			archiveIdx++
			partResult, parseErr := contestarchive.ParseProblemsWithBudget(bytes.NewReader(raw), int64(len(raw)), specs, remainingSourceBytes)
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
			partResult, parseErr := contestarchive.ParseEntriesWithBudget(entries, specs, remainingSourceBytes)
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
			fetched, fetchErr := s.fetchContestBatchImport(r.Context(), rawURL, group.Name, s.contestBatchImportObserver(r, actorID, uploadID, progress, seenLinks, linkCount))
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
			if len(fetched.Content) == 0 || int64(len(fetched.Content)) > contestarchive.MaxZIPBytes {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest ZIP archive must be non-empty and within 32 MiB", nil)
				return contestarchive.Result{}, 0, false
			}
			totalBytes += int64(len(fetched.Content))
			if totalBytes > contestarchive.MaxZIPBytes {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "combined contest uploads exceed the 32 MiB limit", nil)
				return contestarchive.Result{}, 0, false
			}
			partResult, parseErr := contestarchive.ParseProblemsWithBudget(strings.NewReader(fetched.Content), int64(len(fetched.Content)), specs, remainingSourceBytes)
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
	merged, mergeErr := contestarchive.MergeResultsWithBudget(results, specs, contestarchive.MaxZIPBytes)
	if mergeErr != nil {
		writeArchiveParseRejection(w, r, contestID, actorID, mergeErr)
		return contestarchive.Result{}, 0, false
	}
	return merged, totalBytes, true
}

func (s *Server) readContestBatchArchive(w http.ResponseWriter, r *http.Request, actorID, uploadID uuid.UUID, progress bool) ([]byte, bool) {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind == "application/json" {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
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
			if record.Size > contestarchive.MaxZIPBytes {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest ZIP archive exceeds the 32 MiB limit", nil)
				return nil, false
			}
			content, err := s.storageService.Get(r.Context(), record.ID)
			if err != nil {
				s.writeStorageError(w, r, err)
				return nil, false
			}
			if len(content) == 0 || int64(len(content)) > contestarchive.MaxZIPBytes {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest ZIP archive must be non-empty and within 32 MiB", nil)
				return nil, false
			}
			return []byte(content), true
		}
		publishContestBatchProgress(r, judge.ContestBatchPreparation{Phase: "downloading", FileIndex: 1, FileCount: 1})
		fetched, err := s.fetchContestBatchImport(r.Context(), rawURL, input.Name, s.contestBatchImportObserver(r, actorID, uploadID, progress, 1, 1))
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
		if len(fetched.Content) == 0 || int64(len(fetched.Content)) > contestarchive.MaxZIPBytes {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest ZIP archive must be non-empty and within 32 MiB", nil)
			return nil, false
		}
		return []byte(fetched.Content), true
	}

	r.Body = http.MaxBytesReader(w, r.Body, contestBatchMultipartLimit)
	var progressBody *receivingBody
	if progress {
		progressBody = s.trackUploadReceiving(r, actorID, uploadID)
	}
	reader, err := r.MultipartReader()
	if err != nil {
		slog.Warn("contest batch multipart reader failed", "userId", actorID, "contentType", r.Header.Get("Content-Type"), "error", err)
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a ZIP archive in multipart field file", nil)
		return nil, false
	}
	var archive []byte
	seenFile := false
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
			return nil, false
		}
		if part.FormName() != "file" || seenFile {
			_ = part.Close()
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide exactly one file field", nil)
			return nil, false
		}
		seenFile = true
		archive, err = io.ReadAll(io.LimitReader(part, contestarchive.MaxZIPBytes+1))
		_ = part.Close()
		if err != nil || int64(len(archive)) > contestarchive.MaxZIPBytes {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "contest ZIP archive exceeds the 32 MiB limit", nil)
			return nil, false
		}
	}
	if !seenFile || len(archive) == 0 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide a non-empty ZIP archive in multipart field file", nil)
		return nil, false
	}
	return archive, true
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
