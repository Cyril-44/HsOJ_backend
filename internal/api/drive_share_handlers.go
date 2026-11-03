package api

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

func decodeDriveShareBody(w http.ResponseWriter, r *http.Request, limit int64, target any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := decode(r, target); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "share request body exceeds the limit", map[string]any{"limit": limit})
		} else {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid share request", nil)
		}
		return false
	}
	return true
}

func (s *Server) driveSharesList(w http.ResponseWriter, r *http.Request) {
	page, pageSize := parsePageParams(r, 30, 100)
	actor, _ := s.auth.ContextUser(r.Context())
	result, err := s.storageService.ListDriveShares(r.Context(), actor.ID, actor.DisplayName, r.URL.Query().Get("q"), r.URL.Query().Get("entryId"), page, pageSize)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}

func (s *Server) driveShareCreate(w http.ResponseWriter, r *http.Request) {
	var input struct {
		EntryIDs  []string `json:"entryIds"`
		Password  string   `json:"password,omitempty"`
		ExpiresAt string   `json:"expiresAt,omitempty"`
	}
	if !decodeDriveShareBody(w, r, 64<<10, &input) {
		return
	}
	var expires *time.Time
	if input.ExpiresAt != "" {
		value, err := time.Parse(time.RFC3339, input.ExpiresAt)
		if err != nil {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		value = value.UTC()
		expires = &value
	}
	actor, _ := s.auth.ContextUser(r.Context())
	share, err := s.storageService.CreateDriveShare(r.Context(), actor.ID, actor.DisplayName, input.EntryIDs, input.Password, expires)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, share)
}

func (s *Server) driveShareRevoke(w http.ResponseWriter, r *http.Request) {
	shareID, err := uuid.Parse(chi.URLParam(r, "shareId"))
	if err != nil || shareID == uuid.Nil {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	var input struct {
		Revoked *bool  `json:"revoked"`
		Reason  string `json:"reason,omitempty"`
	}
	if !decodeDriveShareBody(w, r, 4<<10, &input) {
		return
	}
	if input.Revoked == nil || len(input.Reason) > 2048 {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if err := s.storageService.SetDriveShareRevoked(r.Context(), actor.ID, shareID, *input.Revoked, strings.TrimSpace(input.Reason)); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"id": shareID, "revoked": *input.Revoked})
}

func (s *Server) fileSharePublic(w http.ResponseWriter, r *http.Request) {
	capabilityID, err := uuid.Parse(chi.URLParam(r, "token"))
	if err != nil {
		writeShareError(w, r, storage.ErrNotFound)
		return
	}
	share, err := s.storageService.DriveSharePublic(r.Context(), capabilityID)
	if err != nil {
		writeShareError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, share)
}

func (s *Server) fileShareDownload(w http.ResponseWriter, r *http.Request) {
	capabilityID, err := uuid.Parse(chi.URLParam(r, "token"))
	if err != nil {
		writeShareError(w, r, storage.ErrNotFound)
		return
	}
	var input struct {
		Password string `json:"password,omitempty"`
	}
	if !decodeDriveShareBody(w, r, 1<<10, &input) {
		return
	}
	if len(input.Password) > 72 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid share password request", nil)
		return
	}
	ip := clientIP(r)
	key := sha256.Sum256([]byte(ip))
	files, err := s.storageService.DriveShareDownload(r.Context(), capabilityID, input.Password, hex.EncodeToString(key[:]))
	if err != nil {
		writeShareError(w, r, err)
		return
	}
	if len(files) == 0 || len(files) > storage.MaxDriveShareFiles {
		writeShareError(w, r, storage.ErrNotFound)
		return
	}
	var total int64
	for _, file := range files {
		if file.Size < 0 || !validDriveInputPath(file.ArchivePath) {
			writeShareError(w, r, storage.ErrNotFound)
			return
		}
		total += file.Size
		if total > storage.MaxDriveShareBytes {
			writeShareError(w, r, storage.ErrShareLimit)
			return
		}
	}
	if len(files) == 1 {
		content, err := s.storageService.GetPinned(r.Context(), files[0].FileID)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		filename := path.Base(files[0].Name)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", safeDownloadContentType(files[0].ContentType))
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = io.WriteString(w, content)
		return
	}
	f, err := os.CreateTemp("", "hsoj-share-*.zip")
	if err != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "storage_unavailable", "cannot stage shared download", nil)
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	archive := zip.NewWriter(f)
	for _, file := range files {
		if r.Context().Err() != nil {
			_ = archive.Close()
			return
		}
		content, err := s.storageService.GetPinned(r.Context(), file.FileID)
		if err != nil {
			_ = archive.Close()
			s.writeStorageError(w, r, err)
			return
		}
		entry, err := archive.Create(file.ArchivePath)
		if err == nil {
			_, err = io.Copy(entry, strings.NewReader(content))
		}
		if err != nil {
			_ = archive.Close()
			httpx.Fail(w, r, http.StatusServiceUnavailable, "storage_unavailable", "cannot create shared archive", nil)
			return
		}
	}
	if err := archive.Close(); err != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "storage_unavailable", "cannot finish shared archive", nil)
		return
	}
	info, err := f.Stat()
	if err != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "storage_unavailable", "cannot read shared archive", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="shared-files.zip"`)
	http.ServeContent(w, r, "shared-files.zip", info.ModTime(), f)
}

func safeDownloadContentType(value string) string {
	parsed, _, err := mime.ParseMediaType(value)
	if err != nil || parsed == "" {
		return "application/octet-stream"
	}
	return parsed
}

func writeShareError(w http.ResponseWriter, r *http.Request, err error) {
	switch err {
	case storage.ErrSharePassword:
		httpx.Fail(w, r, http.StatusForbidden, "invalid_share_password", "share password is incorrect", nil)
	case storage.ErrShareRateLimited:
		httpx.Fail(w, r, http.StatusTooManyRequests, "rate_limited", "too many share password attempts; retry later", nil)
	case storage.ErrShareLimit:
		httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "shared content exceeds the download limit", nil)
	case storage.ErrNotFound:
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "share not found", nil)
	default:
		httpx.Fail(w, r, http.StatusServiceUnavailable, "storage_error", "share unavailable", nil)
	}
}
