package api

import (
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

type driveUploadInput struct {
	Name          string  `json:"name"`
	Content       *string `json:"content,omitempty"`
	ContentBase64 *string `json:"contentBase64,omitempty"`
	ContentType   string  `json:"contentType,omitempty"`
}

type driveURLInput struct {
	URL  string `json:"url"`
	Name string `json:"name,omitempty"`
}

type driveStagedContent struct {
	name, contentType string
	content           []byte
}

func (s *Server) driveEntriesRequest(w http.ResponseWriter, r *http.Request) {
	releaseIngress, ok := s.acquireUploadIngress(w, r)
	if !ok {
		return
	}
	defer releaseIngress()
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "multipart/form-data" {
		s.driveEntriesMultipart(w, r)
		return
	}
	// JSON uploads stay small even when the caller does not request response
	// replay. Idempotency only changes retry behavior, not the request limit.
	r.Body = http.MaxBytesReader(w, r.Body, maxIdempotentRequestBody)
	s.withIdempotency(http.HandlerFunc(s.driveEntriesJSON)).ServeHTTP(w, r)
}

func (s *Server) driveEntriesJSON(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	var input struct {
		ExpectedRevision *int64             `json:"expectedRevision"`
		Directory        string             `json:"directory"`
		OperationID      string             `json:"operationId,omitempty"`
		Files            []driveUploadInput `json:"files,omitempty"`
		URLs             []driveURLInput    `json:"urls,omitempty"`
	}
	decodeErr := decode(r, &input)
	if decodeErr != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(decodeErr, &tooLarge) {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "JSON drive upload exceeds the 2 MiB request body limit", map[string]any{"limit": maxIdempotentRequestBody})
			return
		}
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	if input.ExpectedRevision == nil || *input.ExpectedRevision < 0 || !storage.ValidTreePathOrRoot(input.Directory) || len(input.Files)+len(input.URLs) < 1 || len(input.Files)+len(input.URLs) > storage.MaxDriveUploadFiles {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid drive upload request", nil)
		return
	}
	opID, err := parseDriveOperationID(input.OperationID)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	content := make([]driveStagedContent, 0, len(input.Files)+len(input.URLs))
	var total int64
	for _, file := range input.Files {
		if !validDriveInputPath(file.Name) || (file.Content == nil) == (file.ContentBase64 == nil) {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		var raw []byte
		if file.Content != nil {
			raw = []byte(*file.Content)
		} else {
			raw, err = base64.StdEncoding.DecodeString(*file.ContentBase64)
			if err != nil {
				s.writeStorageError(w, r, storage.ErrInvalid)
				return
			}
		}
		total += int64(len(raw))
		if total > importMaxBytes {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "batch file content exceeds the 200 MiB limit", map[string]any{"limit": importMaxBytes})
			return
		}
		content = append(content, driveStagedContent{name: file.Name, contentType: driveContentType(file.ContentType, file.Name, raw), content: raw})
	}
	for i, link := range input.URLs {
		if strings.TrimSpace(link.URL) == "" || link.Name != "" && !validDriveInputPath(link.Name) {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		fileIndex := len(input.Files) + i + 1
		observer := func(bytes, total int64) {
			if progress {
				p := uploadProgress{Phase: "downloading", FileIndex: fileIndex, FileCount: len(input.Files) + len(input.URLs), Bytes: progressInt(bytes)}
				if total > 0 {
					p.TotalBytes = progressInt(total)
				}
				s.publishUploadProgress(r.Context(), actor.ID, uploadID, p)
			}
		}
		fetched, fetchErr := s.fetchImportObserved(r.Context(), link.URL, link.Name, observer)
		if fetchErr != nil {
			s.writeImportError(w, r, fetchErr)
			return
		}
		if !validDriveInputPath(fetched.Name) {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		total += int64(len(fetched.Content))
		if total > importMaxBytes {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "batch file content exceeds the 200 MiB limit", map[string]any{"limit": importMaxBytes})
			return
		}
		name := fetched.Name
		if link.Name != "" {
			name = link.Name
		}
		content = append(content, driveStagedContent{name: name, contentType: driveContentType(fetched.ContentType, name, []byte(fetched.Content)), content: []byte(fetched.Content)})
	}
	s.commitDriveUploadsProgress(w, r, *input.ExpectedRevision, opID, input.Directory, content, uploadID, progress)
}

func (s *Server) driveEntriesMultipart(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	if r.ContentLength > maxMultipartBytes {
		httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "multipart request exceeds the limit", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMultipartBytes)
	var progressBody *receivingBody
	if progress {
		progressBody = s.trackUploadReceiving(r, actor.ID, uploadID)
	}
	reader, err := r.MultipartReader()
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "expected multipart/form-data", nil)
		return
	}
	fields := map[string]bool{}
	var expected int64 = -1
	var directory, operationID, pendingPath string
	hasPendingPath := false
	files := make([]driveStagedContent, 0)
	var total int64
	failRead := func(readErr error) {
		var tooLarge *http.MaxBytesError
		if errors.As(readErr, &tooLarge) {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "multipart request exceeds the limit", nil)
		} else {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "incomplete or malformed multipart upload", nil)
		}
	}
	for {
		part, nextErr := reader.NextRawPart()
		if nextErr == io.EOF {
			if progressBody != nil {
				progressBody.finish()
			}
			break
		}
		if nextErr != nil {
			failRead(nextErr)
			return
		}
		field := part.FormName()
		if hasPendingPath && field != "files" {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "each relativePath field must immediately precede its files part", nil)
			return
		}
		if field == "relativePath" {
			if hasPendingPath || part.FileName() != "" {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid relativePath field", nil)
				return
			}
			value, readErr := io.ReadAll(io.LimitReader(part, 4097))
			if readErr != nil {
				failRead(readErr)
				return
			}
			pendingPath = string(value)
			if len(value) > 4096 || !validDriveInputPath(pendingPath) {
				s.writeStorageError(w, r, storage.ErrInvalid)
				return
			}
			hasPendingPath = true
			continue
		}
		if field == "files" {
			if !hasPendingPath || part.FileName() == "" || len(files) >= storage.MaxDriveUploadFiles {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "files must follow a relativePath field and the batch is limited to 500 files", nil)
				return
			}
			if path.Base(pendingPath) != importSanitizeName(part.FileName()) {
				s.writeStorageError(w, r, storage.ErrInvalid)
				return
			}
			remaining := int64(importMaxBytes) - total
			if remaining < 0 {
				remaining = 0
			}
			raw, readErr := io.ReadAll(io.LimitReader(part, remaining+1))
			if readErr != nil {
				failRead(readErr)
				return
			}
			if int64(len(raw)) > remaining {
				httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "batch file content exceeds the 200 MiB limit", map[string]any{"limit": importMaxBytes})
				return
			}
			total += int64(len(raw))
			ct, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
			files = append(files, driveStagedContent{name: pendingPath, contentType: driveContentType(ct, pendingPath, raw), content: raw})
			pendingPath = ""
			hasPendingPath = false
			continue
		}
		if part.FileName() != "" || field != "expectedRevision" && field != "directory" && field != "operationId" || fields[field] {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid multipart upload metadata", nil)
			return
		}
		fields[field] = true
		value, readErr := io.ReadAll(io.LimitReader(part, 4097))
		if readErr != nil {
			failRead(readErr)
			return
		}
		if len(value) > 4096 {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		switch field {
		case "expectedRevision":
			expected, err = strconv.ParseInt(string(value), 10, 64)
			if err != nil || expected < 0 {
				s.writeStorageError(w, r, storage.ErrInvalid)
				return
			}
		case "directory":
			directory = string(value)
		case "operationId":
			operationID = string(value)
		}
	}
	if hasPendingPath || expected < 0 || !storage.ValidTreePathOrRoot(directory) || len(files) == 0 {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	opID, err := parseDriveOperationID(operationID)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	s.commitDriveUploadsProgress(w, r, expected, opID, directory, files, uploadID, progress)
}

func (s *Server) commitDriveUploads(w http.ResponseWriter, r *http.Request, expected int64, opID uuid.UUID, directory string, files []driveStagedContent) {
	s.commitDriveUploadsProgress(w, r, expected, opID, directory, files, uuid.Nil, false)
}

func (s *Server) commitDriveUploadsProgress(w http.ResponseWriter, r *http.Request, expected int64, opID uuid.UUID, directory string, files []driveStagedContent, uploadID uuid.UUID, progress bool) {
	actor, _ := s.auth.ContextUser(r.Context())
	release, queueErr := s.acquireUploadDestination(w, r, actor.ID, uploadID, "drive:"+actor.ID.String(), progress)
	if queueErr != nil {
		return
	}
	defer release()
	staged := make([]storage.FileRecord, 0, len(files))
	additions := make([]storage.TreeEntry, 0, len(files))
	if progress {
		s.publishUploadProgress(r.Context(), actor.ID, uploadID, uploadProgress{Phase: "saving", FileCount: len(files)})
	}
	for _, file := range files {
		record, err := s.storageService.PrepareUserData(r.Context(), actor.ID, file.name, string(file.content), file.contentType)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		staged = append(staged, *record)
		base := path.Base(file.name)
		additions = append(additions, storage.TreeEntry{ID: record.ID, Path: file.name, Name: base, Kind: storage.TreeFile, FileID: record.ID, Size: record.Size, CreatedAt: record.CreatedAt, ContentType: record.ContentType, Checksum: record.Checksum})
	}
	if progress {
		s.publishUploadProgress(r.Context(), actor.ID, uploadID, uploadProgress{Phase: "committing", FileCount: len(files)})
	}
	var result storage.DriveMutationResult
	var err error
	_, pendingErr := s.storageService.PendingDriveUpload(r.Context(), actor.ID, opID)
	if pendingErr == nil {
		if stageErr := s.storageService.StageDriveUpload(r.Context(), actor.ID, opID, expected, directory, additions, staged); stageErr != nil {
			s.writeStorageError(w, r, stageErr)
			return
		}
		var conflict *storage.DriveUploadConflict
		result, conflict, err = s.storageService.ApplyPendingDriveUpload(r.Context(), actor.ID, actor.DisplayName, opID, nil)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		if conflict != nil {
			writeDriveUploadConflict(w, r, opID, conflict)
			return
		}
	} else if !errors.Is(pendingErr, storage.ErrNotFound) {
		s.writeStorageError(w, r, pendingErr)
		return
	} else {
		result, err = s.storageService.ApplyDriveOperation(r.Context(), actor.ID, actor.DisplayName, expected, opID, "upload", "", storage.TreeOperation{Action: "upload", DestinationPath: directory, Additions: additions}, staged)
	}
	if err != nil {
		if !errors.Is(err, storage.ErrTreeCollision) && !errors.Is(err, storage.ErrDrivePendingUpload) {
			s.writeStorageError(w, r, err)
			return
		}
		if stageErr := s.storageService.StageDriveUpload(r.Context(), actor.ID, opID, expected, directory, additions, staged); stageErr != nil {
			s.writeStorageError(w, r, stageErr)
			return
		}
		var conflict *storage.DriveUploadConflict
		result, conflict, err = s.storageService.ApplyPendingDriveUpload(r.Context(), actor.ID, actor.DisplayName, opID, nil)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		if conflict != nil {
			writeDriveUploadConflict(w, r, opID, conflict)
			return
		}
	}
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	if result.Revision > 0 {
		w.Header().Set("X-HsOJ-Revision", strconv.FormatInt(result.Revision, 10))
		w.Header().Set("X-HsOJ-Base-Revision", strconv.FormatInt(result.Revision-1, 10))
	}
	httpx.Write(w, r, http.StatusCreated, result)
}

func writeDriveUploadConflict(w http.ResponseWriter, r *http.Request, operationID uuid.UUID, conflict *storage.DriveUploadConflict) {
	httpx.Fail(w, r, http.StatusConflict, "drive_upload_conflict", "one upload path conflicts with the current drive; choose replace, rename, or discard", map[string]any{
		"operationId": operationID.String(), "choiceIndex": conflict.ChoiceIndex, "conflict": conflict.Conflict,
	})
}

func (s *Server) driveUploadResolve(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxIdempotentRequestBody)
	actor, _ := s.auth.ContextUser(r.Context())
	opID, err := uuid.Parse(chi.URLParam(r, "operationId"))
	if err != nil || opID == uuid.Nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	var input struct {
		Choices []storage.DriveUploadChoice `json:"choices"`
	}
	if decodeErr := decode(r, &input); decodeErr != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(decodeErr, &tooLarge) {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "drive upload choices exceed the 2 MiB request body limit", map[string]any{"limit": maxIdempotentRequestBody})
			return
		}
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	if len(input.Choices) > storage.MaxDriveUploadFiles {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	for _, choice := range input.Choices {
		if choice.Action != "replace" && choice.Action != "rename" && choice.Action != "discard" {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
	}
	release, queueErr := s.acquireUploadDestination(w, r, actor.ID, uuid.Nil, "drive:"+actor.ID.String(), false)
	if queueErr != nil {
		return
	}
	defer release()
	result, conflict, err := s.storageService.ApplyPendingDriveUpload(r.Context(), actor.ID, actor.DisplayName, opID, input.Choices)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	if conflict != nil {
		writeDriveUploadConflict(w, r, opID, conflict)
		return
	}
	if result.Revision > 0 {
		w.Header().Set("X-HsOJ-Revision", strconv.FormatInt(result.Revision, 10))
	}
	httpx.Write(w, r, http.StatusCreated, result)
}

func (s *Server) driveOperation(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ExpectedRevision *int64   `json:"expectedRevision"`
		Action           string   `json:"action"`
		EntryIDs         []string `json:"entryIds,omitempty"`
		DestinationPath  string   `json:"destinationPath,omitempty"`
		Name             string   `json:"name,omitempty"`
		Reason           string   `json:"reason,omitempty"`
		Replace          bool     `json:"replace,omitempty"`
		OperationID      string   `json:"operationId,omitempty"`
	}
	if decode(r, &input) != nil || input.ExpectedRevision == nil || *input.ExpectedRevision < 0 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "expectedRevision and an operation are required", nil)
		return
	}
	opID, err := parseDriveOperationID(input.OperationID)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if input.Action == "extract" {
		s.driveExtract(w, r, actor.ID, actor.DisplayName, *input.ExpectedRevision, opID, input.EntryIDs, input.DestinationPath, strings.TrimSpace(input.Reason), input.Replace)
		return
	}
	result, err := s.storageService.ApplyDriveOperation(r.Context(), actor.ID, actor.DisplayName, *input.ExpectedRevision, opID, input.Action, strings.TrimSpace(input.Reason), storage.TreeOperation{
		Action: input.Action, EntryIDs: input.EntryIDs, DestinationPath: input.DestinationPath, Name: input.Name, Replace: input.Replace,
	}, nil)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}

func (s *Server) driveEntriesList(w http.ResponseWriter, r *http.Request) {
	page, pageSize := parsePageParams(r, 50, 100)
	actor, _ := s.auth.ContextUser(r.Context())
	result, err := s.storageService.ListDriveEntries(r.Context(), actor.ID, actor.DisplayName, r.URL.Query().Get("path"), r.URL.Query().Get("q"), page, pageSize)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}

func (s *Server) driveHistory(w http.ResponseWriter, r *http.Request) {
	page, pageSize := parsePageParams(r, 30, 100)
	actor, _ := s.auth.ContextUser(r.Context())
	result, err := s.storageService.DriveHistory(r.Context(), actor.ID, actor.DisplayName, page, pageSize)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}

func (s *Server) driveHistoryDetail(w http.ResponseWriter, r *http.Request) {
	operationID, err := uuid.Parse(chi.URLParam(r, "operationId"))
	if err != nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	page, pageSize := parsePageParams(r, 50, 100)
	actor, _ := s.auth.ContextUser(r.Context())
	result, err := s.storageService.DriveHistoryDetail(r.Context(), actor.ID, actor.DisplayName, operationID, r.URL.Query().Get("source"), r.URL.Query().Get("path"), r.URL.Query().Get("q"), page, pageSize)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}

func (s *Server) driveHistoryChanges(w http.ResponseWriter, r *http.Request) {
	operationID, err := uuid.Parse(chi.URLParam(r, "operationId"))
	if err != nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	page, pageSize := parsePageParams(r, 50, 100)
	actor, _ := s.auth.ContextUser(r.Context())
	result, err := s.storageService.DriveHistoryChanges(r.Context(), actor.ID, operationID, page, pageSize)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}

func (s *Server) driveHistoryRestore(w http.ResponseWriter, r *http.Request) {
	operationID, err := uuid.Parse(chi.URLParam(r, "operationId"))
	if err != nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	var input struct {
		ExpectedRevision *int64   `json:"expectedRevision"`
		EntryIDs         []string `json:"entryIds"`
		DestinationPath  string   `json:"destinationPath,omitempty"`
		Source           string   `json:"source,omitempty"`
		Replace          bool     `json:"replace,omitempty"`
		Reason           string   `json:"reason,omitempty"`
		OperationID      string   `json:"operationId,omitempty"`
	}
	if decode(r, &input) != nil || input.ExpectedRevision == nil || *input.ExpectedRevision < 0 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "expectedRevision is required", nil)
		return
	}
	requestID, err := parseDriveOperationID(input.OperationID)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	if input.Source == "" {
		input.Source = "after"
	}
	actor, _ := s.auth.ContextUser(r.Context())
	result, err := s.storageService.RestoreDriveEntries(r.Context(), actor.ID, actor.DisplayName, *input.ExpectedRevision, requestID, operationID, input.Source, input.EntryIDs, input.DestinationPath, input.Replace, strings.TrimSpace(input.Reason))
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}

func parseDriveOperationID(raw string) (uuid.UUID, error) {
	if strings.TrimSpace(raw) == "" {
		return uuid.New(), nil
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, storage.ErrInvalid
	}
	return id, nil
}

func validDriveInputPath(raw string) bool {
	if !utf8.ValidString(raw) || len(raw) > 4096 || raw == "" || strings.ContainsAny(raw, "\\\x00\r\n") || strings.HasPrefix(raw, "/") {
		return false
	}
	for _, segment := range strings.Split(raw, "/") {
		if segment == "" || segment == "." || segment == ".." || len(segment) > 255 || strings.TrimSpace(segment) == "" {
			return false
		}
	}
	return path.Clean(raw) == raw
}

func driveContentType(contentType, name string, raw []byte) string {
	if parsed, _, err := mime.ParseMediaType(contentType); err == nil && parsed != "" {
		return parsed
	}
	if guessed := mime.TypeByExtension(strings.ToLower(path.Ext(name))); guessed != "" {
		parsed, _, _ := mime.ParseMediaType(guessed)
		return parsed
	}
	if len(raw) == 0 {
		return "application/octet-stream"
	}
	return http.DetectContentType(raw)
}

func (s *Server) writeImportError(w http.ResponseWriter, r *http.Request, err error) {
	var imp *importError
	if errors.As(err, &imp) {
		httpx.Fail(w, r, imp.status, imp.code, imp.message, imp.details)
		return
	}
	s.writeStorageError(w, r, err)
}
