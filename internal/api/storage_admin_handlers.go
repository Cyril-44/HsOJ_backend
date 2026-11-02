package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/audit"
	"hsoj/internal/auth"
	"hsoj/internal/domain"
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
	page, pageSize := parsePageParams(r, 50, 100)
	users, total := s.auth.ListAdminUsersPage(r.URL.Query().Get("q"), r.URL.Query().Get("role"), active, page, pageSize)
	ids := make([]uuid.UUID, 0, len(users))
	for _, user := range users {
		ids = append(ids, user.ID)
	}
	overrides := s.domainService.OverridesForUsers(domain.GlobalDomainID, ids)
	type adminUserView struct {
		auth.AdminUser
		AllowPermissions []string `json:"allowPermissions"`
		DenyPermissions  []string `json:"denyPermissions"`
	}
	items := make([]adminUserView, 0, len(users))
	for _, user := range users {
		value := overrides[user.ID]
		items = append(items, adminUserView{user, value.AllowPermissions, value.DenyPermissions})
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"items": items, "total": total, "page": page, "pageSize": pageSize,
	})
}

func (s *Server) adminSetPassword(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	target, err := uuid.Parse(chi.URLParam(r, "userId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid user id", nil)
		return
	}
	if target == actor.ID {
		httpx.Fail(w, r, 403, "forbidden", "use account settings to change your own password", nil)
		return
	}
	var input struct {
		Password string `json:"newPassword"`
		Reason   string `json:"reason"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		httpx.Fail(w, r, 400, "invalid_input", "newPassword and a non-empty reason are required", nil)
		return
	}
	err = s.auth.AdminSetPassword(actor.ID, target, input.Password, strings.TrimSpace(input.Reason))
	if errors.Is(err, auth.ErrInvalidProfile) {
		httpx.Fail(w, r, 400, "invalid_input", "password must be 12-72 bytes", map[string]any{"field": "newPassword", "reason": "length"})
		return
	}
	if errors.Is(err, auth.ErrUnauthorized) {
		httpx.Fail(w, r, 404, "not_found", "user not found", nil)
		return
	}
	if err != nil {
		slog.Error("admin password update failed", "target", target, "error", err)
		httpx.Fail(w, r, 500, "internal_error", "password update failed", nil)
		return
	}
	if s.stateStore == nil {
		s.auditLog.Record(audit.SourceAdmin, "password_reset", actor.ID, "user", target.String(), "管理员修改用户密码", input.Reason, nil)
	}
	httpx.Write(w, r, 200, map[string]bool{"passwordChanged": true})
}

// adminLogs serves the site-wide audit log: one random-access page plus the
// total, optionally filtered to a comma-separated source list.
func (s *Server) adminLogs(w http.ResponseWriter, r *http.Request) {
	filter, err := parseLogFilter(r)
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", err.Error(), nil)
		return
	}
	page, pageSize := parsePageParams(r, 50, 100)
	items, total := s.auditLog.QueryFiltered(filter, page, pageSize)
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"items": items, "total": total, "page": page, "pageSize": pageSize,
		"availableSources": audit.Sources, "availableActions": s.auditLog.ActionOptions(),
	})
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
		if err := s.auth.AdminSetRole(actor.ID, targetID, *input.Role, input.Reason); err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "role must be user, moderator or admin", nil)
			return
		}
		if s.stateStore == nil {
			s.auditLog.Record(audit.SourceAdmin, "role_change", actor.ID, "user", targetID.String(),
				"调整用户角色为 "+*input.Role, input.Reason, map[string]any{"role": *input.Role})
		}
		slog.Info("admin role changed", "target", targetID, "role", *input.Role, "actor", actor.ID, "reason", input.Reason)
	} else {
		if err := s.auth.AdminSetActive(actor.ID, targetID, *input.IsActive, input.Reason); err != nil {
			httpx.Fail(w, r, http.StatusNotFound, "not_found", "user not found", nil)
			return
		}
		state := "解封用户"
		if !*input.IsActive {
			state = "封禁用户"
		}
		if s.stateStore == nil {
			s.auditLog.Record(audit.SourceAdmin, "account_state", actor.ID, "user", targetID.String(),
				state, input.Reason, map[string]any{"isActive": *input.IsActive})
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
	filtered := make([]storage.DriveNode, 0, len(nodes))
	for _, node := range nodes {
		if r.URL.Query().Get("showDeleted") == "true" || node.DeletedAt == nil {
			filtered = append(filtered, node)
		}
	}
	httpx.Write(w, r, http.StatusOK, resourcePage(r, filtered, 30))
}

func (s *Server) driveUpload(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name          string  `json:"name"`
		ContentType   string  `json:"contentType"`
		Content       *string `json:"content"`
		ContentBase64 *string `json:"contentBase64"`
		URL           string  `json:"url,omitempty"`
		NodeID        string  `json:"nodeId,omitempty"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid upload request", nil)
		return
	}
	content := ""
	if input.URL != "" {
		// External-link import: pull from a vetted temp-file host (same
		// allowlist, bounds and import_* error codes as /files/import) and
		// store the bytes as a drive node / new node version.
		if input.Content != nil || input.ContentBase64 != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "url is mutually exclusive with content/contentBase64", nil)
			return
		}
		fetched, err := s.fetchImport(r.Context(), input.URL, input.Name)
		if err != nil {
			var imp *importError
			if errors.As(err, &imp) {
				httpx.Fail(w, r, imp.status, imp.code, imp.message, imp.details)
				return
			}
			s.writeStorageError(w, r, err)
			return
		}
		content = fetched.Content
		if input.ContentType == "" {
			input.ContentType = fetched.ContentType
		}
		if input.Name == "" {
			input.Name = fetched.Name
		}
	} else {
		var err error
		content, err = fileContent(input.Content, input.ContentBase64)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
	}
	s.saveDriveUpload(w, r, input.Name, input.NodeID, input.ContentType, content)
}

func (s *Server) driveDelete(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Reason string `json:"reason"`
	}
	_ = decode(r, &input)
	if len(input.Reason) > 2048 {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	s.deleteDriveSelection(w, r, []string{chi.URLParam(r, "nodeId")}, input.Reason)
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

func (s *Server) writeStorageError(w http.ResponseWriter, r *http.Request, err error) {
	switch err {
	case storage.ErrEditorRevisionConflict:
		httpx.Fail(w, r, 409, "revision_conflict", "problem revision changed; preserve local edits and reload before retrying", nil)
	case storage.ErrHistoryConflict:
		httpx.Fail(w, r, http.StatusConflict, "file_history_conflict", "文件列表已变化，请刷新文件历史后重试", nil)
	case storage.ErrNotFound:
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "file not found", nil)
	case storage.ErrForbidden:
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "permission denied", nil)
	case storage.ErrInvalid:
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid storage request", nil)
	default:
		slog.Error("storage request failed", "error", err)
		httpx.Fail(w, r, http.StatusInternalServerError, "storage_error", "storage unavailable", nil)
	}
}
