package api

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

// ---------------------------------------------------------------------------
// Admin user management (platform administrators; /admin v2 captcha policy).

func (s *Server) requirePlatformAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := s.auth.ContextUser(r.Context())
		if !ok || !s.auth.IsAdmin(u.ID) {
			httpx.Fail(w, r, http.StatusForbidden, "forbidden", "platform administrator required", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) adminListUsers(w http.ResponseWriter, r *http.Request) {
	var active *bool
	if raw := r.URL.Query().Get("active"); raw != "" {
		value := raw == "true"
		active = &value
	}
	users := s.auth.ListAdminUsers(r.URL.Query().Get("q"), r.URL.Query().Get("role"), active)
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": users})
}

func (s *Server) adminPatchUser(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	targetID, err := uuid.Parse(chi.URLParam(r, "userId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid user id", nil)
		return
	}
	var input struct {
		Role     *string `json:"role"`
		IsActive *bool   `json:"isActive"`
		Reason   string  `json:"reason"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "a non-empty reason and at most one of role/isActive are required", nil)
		return
	}
	if (input.Role != nil) == (input.IsActive != nil) {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provide exactly one of role or isActive", nil)
		return
	}
	if targetID == actor.ID {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "administrators cannot modify their own account here", nil)
		return
	}
	if input.Role != nil {
		if err := s.auth.SetRole(targetID, *input.Role); err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "role must be user, moderator or admin", nil)
			return
		}
		slog.Info("admin role changed", "target", targetID, "role", *input.Role, "actor", actor.ID, "reason", input.Reason)
	} else {
		if err := s.auth.SetActive(targetID, *input.IsActive); err != nil {
			httpx.Fail(w, r, http.StatusNotFound, "not_found", "user not found", nil)
			return
		}
		slog.Info("admin account state changed", "target", targetID, "active", *input.IsActive, "actor", actor.ID, "reason", input.Reason)
	}
	users := s.auth.ListAdminUsers("", "", nil)
	for _, user := range users {
		if user.ID == targetID {
			httpx.Write(w, r, http.StatusOK, user)
			return
		}
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"id": targetID})
}

// ---------------------------------------------------------------------------
// Cloud drive (personal file storage in MinIO with version history).

func (s *Server) driveMe(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	drive, err := s.storageService.EnsureUserDrive(r.Context(), u.ID, u.DisplayName)
	if err != nil {
		httpx.Fail(w, r, http.StatusInternalServerError, "storage_error", "drive unavailable", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, drive)
}

func (s *Server) driveNodes(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	nodes, err := s.storageService.Nodes(u.ID)
	if err != nil {
		httpx.Fail(w, r, http.StatusInternalServerError, "storage_error", "drive unavailable", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": nodes})
}

func (s *Server) driveUpload(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Name        string `json:"name"`
		ContentType string `json:"contentType"`
		Content     string `json:"content"`
		NodeID      string `json:"nodeId,omitempty"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid upload request", nil)
		return
	}
	if input.NodeID != "" {
		nodeID, err := uuid.Parse(input.NodeID)
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid nodeId", nil)
			return
		}
		node, err := s.storageService.NewVersion(r.Context(), u.ID, nodeID.String(), input.ContentType, input.Content)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		httpx.Write(w, r, http.StatusCreated, node)
		return
	}
	node, err := s.storageService.Upload(r.Context(), u.ID, input.Name, input.ContentType, input.Content)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, node)
}

func (s *Server) driveDelete(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	nodeID, err := uuid.Parse(chi.URLParam(r, "nodeId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid node id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	_ = decode(r, &input)
	if err := s.storageService.Delete(r.Context(), u.ID, nodeID); err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	slog.Info("drive file deleted", "nodeId", nodeID, "actor", u.ID, "reason", input.Reason)
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) driveVersions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	nodeID, err := uuid.Parse(chi.URLParam(r, "nodeId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid node id", nil)
		return
	}
	versions, err := s.storageService.Versions(u.ID, nodeID)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": versions})
}

func (s *Server) driveRestoreVersion(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	nodeID, err := uuid.Parse(chi.URLParam(r, "nodeId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid node id", nil)
		return
	}
	versionNo, err := strconv.Atoi(chi.URLParam(r, "versionNo"))
	if err != nil || versionNo < 1 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid version number", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "reason is required", nil)
		return
	}
	node, err := s.storageService.RestoreVersion(r.Context(), u.ID, nodeID, versionNo)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, node)
}

func (s *Server) driveDownload(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	fileID, err := uuid.Parse(chi.URLParam(r, "fileId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid file id", nil)
		return
	}
	// Ownership: the file must belong to one of the caller's drive nodes.
	nodes, err := s.storageService.Nodes(u.ID)
	if err != nil {
		httpx.Fail(w, r, http.StatusInternalServerError, "storage_error", "drive unavailable", nil)
		return
	}
	owned := false
	for _, node := range nodes {
		if node.FileID == fileID.String() {
			owned = true
			break
		}
	}
	if !owned {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "file not visible", nil)
		return
	}
	if url, ok, err := s.storageService.Presign(r.Context(), fileID.String()); err == nil && ok {
		httpx.Write(w, r, http.StatusOK, map[string]any{"fileId": fileID, "url": url, "expiresIn": 300})
		return
	}
	content, err := s.storageService.Get(r.Context(), fileID.String())
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"fileId": fileID, "url": "/files/" + fileID.String() + "/raw", "expiresIn": 300, "preview": content})
}

func (s *Server) writeStorageError(w http.ResponseWriter, r *http.Request, err error) {
	switch err {
	case storage.ErrNotFound:
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "file not found", nil)
	case storage.ErrForbidden:
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "permission denied", nil)
	default:
		slog.Error("storage request failed", "error", err)
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid storage request", nil)
	}
}
