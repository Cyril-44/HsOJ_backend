package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
)

// JSON writes retain their idempotency contract. Multipart bodies use the
// bounded file transport instead of buffering them in the JSON replay cache.
func (s *Server) driveUploadRequest(w http.ResponseWriter, r *http.Request) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "multipart/form-data" {
		s.driveUploadMultipart(w, r)
		return
	}
	s.withIdempotency(http.HandlerFunc(s.driveUpload)).ServeHTTP(w, r)
}

func (s *Server) driveUploadMultipart(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > maxMultipartBytes {
		httpx.Fail(w, r, 413, "request_too_large", "multipart request exceeds the limit", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMultipartBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "expected multipart/form-data", nil)
		return
	}
	failRead := func(err error) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpx.Fail(w, r, 413, "request_too_large", "multipart request exceeds the limit", nil)
		} else {
			httpx.Fail(w, r, 400, "invalid_input", "incomplete or malformed multipart upload", nil)
		}
	}
	fields := make(map[string]bool)
	var name, nodeID, contentType string
	var content []byte
	fileSeen := false
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			failRead(err)
			return
		}
		field := part.FormName()
		if fields[field] || (field != "name" && field != "nodeId" && field != "file") || (fileSeen && field != "file") {
			httpx.Fail(w, r, 400, "invalid_input", "name and nodeId must precede exactly one file part", nil)
			return
		}
		fields[field] = true
		if field != "file" {
			value, err := io.ReadAll(io.LimitReader(part, 4097))
			if err != nil {
				failRead(err)
				return
			}
			if len(value) > 4096 || part.FileName() != "" {
				httpx.Fail(w, r, 400, "invalid_input", "invalid upload metadata", nil)
				return
			}
			if field == "name" {
				name = strings.TrimSpace(string(value))
				if len(name) > 255 {
					httpx.Fail(w, r, 400, "invalid_input", "file name exceeds 255 bytes", nil)
					return
				}
			} else {
				nodeID = strings.TrimSpace(string(value))
				if nodeID != "" {
					if _, err := uuid.Parse(nodeID); err != nil {
						httpx.Fail(w, r, 400, "invalid_input", "invalid nodeId", nil)
						return
					}
				}
			}
			continue
		}
		fileSeen = true
		if name == "" {
			name = importSanitizeName(part.FileName())
		}
		if nodeID == "" && (name == "" || len(name) > 255) {
			httpx.Fail(w, r, 400, "invalid_input", "a file name of at most 255 bytes is required", nil)
			return
		}
		content, err = io.ReadAll(io.LimitReader(part, importMaxBytes+1))
		if len(content) > importMaxBytes {
			httpx.Fail(w, r, 413, "request_too_large", "uploaded file exceeds the 200 MiB limit", nil)
			return
		}
		if err != nil {
			failRead(err)
			return
		}
		contentType, _, _ = mime.ParseMediaType(part.Header.Get("Content-Type"))
	}
	if !fileSeen {
		httpx.Fail(w, r, 400, "invalid_input", "a file part is required", nil)
		return
	}
	if contentType == "" || contentType == "application/octet-stream" {
		if guessed := mime.TypeByExtension(strings.ToLower(path.Ext(name))); guessed != "" {
			contentType = guessed
		} else {
			contentType = http.DetectContentType(content)
		}
	}
	s.saveDriveUpload(w, r, name, nodeID, contentType, string(content))
}

// All three input modes append the same immutable drive history.
func (s *Server) saveDriveUpload(w http.ResponseWriter, r *http.Request, name, nodeID, contentType, content string) {
	u, _ := s.auth.ContextUser(r.Context())
	if nodeID != "" {
		id, err := uuid.Parse(nodeID)
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "invalid nodeId", nil)
			return
		}
		node, err := s.storageService.NewVersion(r.Context(), u.ID, id.String(), contentType, content)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		httpx.Write(w, r, http.StatusCreated, node)
		return
	}
	node, err := s.storageService.Upload(r.Context(), u.ID, name, contentType, content)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, node)
}
