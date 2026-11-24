package api

import (
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	contract "hsoj/api"
	"hsoj/internal/audit"
	"hsoj/internal/auth"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/platform/iplocation"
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

func (s *Server) requireAdminCapability(code string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, ok := s.auth.ContextUser(r.Context())
			if !ok {
				httpx.Fail(w, r, http.StatusForbidden, "forbidden", "administrator capability required", nil)
				return
			}
			permissions, err := s.teamService.AdminPermissions(r.Context(), u.ID)
			if err != nil {
				slog.Error("admin capability resolution failed", "user", u.ID, "code", code, "error", err)
				httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "authorization could not be checked", nil)
				return
			}
			for _, permission := range permissions {
				if permission == code {
					next.ServeHTTP(w, r)
					return
				}
			}
			httpx.Fail(w, r, http.StatusForbidden, "forbidden", "administrator capability required", nil)
		})
	}
}

func (s *Server) adminListUsers(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	current, exists := s.auth.UserByID(actor.ID)
	if !exists || !current.IsActive {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "active administrator required", nil)
		return
	}
	var active *bool
	if raw := r.URL.Query().Get("active"); raw != "" {
		value := raw == "true"
		active = &value
	}
	page, pageSize := parsePageParams(r, 50, 100)
	requestedRole := r.URL.Query().Get("role")
	if current.Role != "admin" {
		if requestedRole != "" && requestedRole != "user" {
			requestedRole = "__no_match__"
		} else {
			requestedRole = "user"
		}
	}
	users, total := s.auth.ListAdminUsersPage(r.URL.Query().Get("q"), requestedRole, active, page, pageSize)
	ids := make([]uuid.UUID, 0, len(users))
	for _, user := range users {
		ids = append(ids, user.ID)
	}
	overrides, defaults, err := s.teamService.PermissionSettingsForUsers(r.Context(), uuid.Nil, ids)
	if err != nil {
		slog.Error("admin effective permission projection failed", "error", err)
		httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "user list could not be loaded", nil)
		return
	}
	type adminUserView struct {
		auth.AdminUser
		AllowPermissions   []string `json:"allowPermissions"`
		DenyPermissions    []string `json:"denyPermissions"`
		DefaultPermissions []string `json:"defaultPermissions"`
	}
	items := make([]adminUserView, 0, len(users))
	for _, user := range users {
		value := overrides[user.ID]
		items = append(items, adminUserView{user, value.AllowPermissions, value.DenyPermissions, defaults[user.ID]})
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
	if errors.Is(err, auth.ErrForbidden) {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "account cannot be managed by this administrator", nil)
		return
	}
	if err != nil {
		slog.Error("admin password update failed", "target", target, "error", err)
		httpx.Fail(w, r, 500, "internal_error", "password update failed", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]bool{"passwordChanged": true})
}

func (s *Server) adminSetUserTags(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	target, err := uuid.Parse(chi.URLParam(r, "userId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid user id", nil)
		return
	}
	var input struct {
		Tags   []string `json:"tags"`
		Reason string   `json:"reason"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		httpx.Fail(w, r, 400, "invalid_input", "tags and a non-empty reason are required", nil)
		return
	}
	tags, err := s.auth.AdminSetTags(r.Context(), actor.ID, target, input.Tags, input.Reason)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidProfile):
			httpx.Fail(w, r, 400, "invalid_tags", err.Error(), nil)
		case errors.Is(err, auth.ErrForbidden):
			httpx.Fail(w, r, 403, "forbidden", err.Error(), nil)
		case errors.Is(err, auth.ErrUnauthorized):
			httpx.Fail(w, r, 404, "not_found", "user not found", nil)
		default:
			slog.Error("admin user tags update failed", "target", target, "error", err)
			httpx.Fail(w, r, 500, "internal_error", "user tags update failed", nil)
		}
		return
	}
	httpx.Write(w, r, 200, map[string]any{
		"userId": target,
		"tags":   tags,
	})
}

type adminLogItem struct {
	audit.RequestEvent
	IPLocation *iplocation.Location `json:"ipLocation,omitempty"`
}

func requestEventIP(event audit.RequestEvent) string {
	ip, _ := event.Detail["ip"].(string)
	return ip
}

// adminLogs serves one page of request audit events and the operation catalog.
// IP locations are derived only for the returned page.
func (s *Server) adminLogs(w http.ResponseWriter, r *http.Request) {
	filter, err := parseRequestLogFilter(r)
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", err.Error(), nil)
		return
	}
	page, pageSize := parsePageParams(r, 50, 100)
	if s.stateStore == nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "database_required", "database is required", nil)
		return
	}
	items, total, err := audit.QueryRequestEvents(r.Context(), s.stateStore.DB, filter, page, pageSize)
	if err != nil {
		httpx.Fail(w, r, http.StatusInternalServerError, "database_error", "cannot read operation logs", nil)
		return
	}
	dtoItems := make([]adminLogItem, 0, len(items))
	for _, item := range items {
		dto := adminLogItem{RequestEvent: item, IPLocation: s.ipLocations.Locate(requestEventIP(item))}
		dtoItems = append(dtoItems, dto)
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"items": dtoItems, "total": total, "page": page, "pageSize": pageSize,
		"catalog": contract.Catalog(),
	})
}

func (s *Server) auditSettings(w http.ResponseWriter, r *http.Request) {
	if s.stateStore == nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "database_required", "database is required", nil)
		return
	}
	settings, err := audit.LoadSettings(r.Context(), s.stateStore.DB, operationDefaults())
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "cannot read audit settings", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"catalog": contract.Catalog(), "enabled": settings.Enabled, "revisionNo": settings.RevisionNo})
}

func (s *Server) updateAuditSettings(w http.ResponseWriter, r *http.Request) {
	if s.stateStore == nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "database_required", "database is required", nil)
		return
	}
	var input struct {
		Catalog    []contract.Operation `json:"catalog"`
		Enabled    map[string]bool      `json:"enabled"`
		RevisionNo int64                `json:"revisionNo"`
	}
	if decode(r, &input) != nil || input.RevisionNo < 0 || input.Enabled == nil {
		httpx.Fail(w, r, 400, "invalid_input", "catalog, enabled and revisionNo are required", nil)
		return
	}
	if !samePublicOperationCatalog(input.Catalog, contract.Catalog()) {
		httpx.Fail(w, r, http.StatusConflict, "catalog_changed", "operation catalog changed; reload and retry", nil)
		return
	}
	known := operationDefaults()
	for id := range input.Enabled {
		if _, ok := known[id]; !ok {
			httpx.Fail(w, r, 400, "invalid_input", "unknown operationId", map[string]any{"operationId": id})
			return
		}
	}
	for id := range known {
		if _, ok := input.Enabled[id]; !ok {
			httpx.Fail(w, r, 400, "invalid_input", "enabled must include every catalog operation", map[string]any{"operationId": id})
			return
		}
	}
	settings, ok, err := audit.UpdateSettings(r.Context(), s.stateStore.DB, audit.Settings{Enabled: input.Enabled}, input.RevisionNo)
	if err != nil {
		httpx.Fail(w, r, 500, "database_error", "cannot update audit settings", nil)
		return
	}
	if !ok {
		httpx.Fail(w, r, http.StatusConflict, "revision_conflict", "audit settings changed; reload and retry", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"catalog": contract.Catalog(), "enabled": settings.Enabled, "revisionNo": settings.RevisionNo})
}

// LegacyCaptchaID is internal routing metadata and intentionally omitted from
// JSON. Compare the public catalog fields so a GET/PUT round trip is stable.
func samePublicOperationCatalog(got, want []contract.Operation) bool {
	if len(got) != len(want) {
		return false
	}
	public := func(operations []contract.Operation) []contract.Operation {
		out := append([]contract.Operation(nil), operations...)
		for i := range out {
			out[i].LegacyCaptchaID = ""
		}
		return out
	}
	return reflect.DeepEqual(public(got), public(want))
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
		if current, ok := s.auth.UserByID(actor.ID); !ok || !current.IsActive || current.Role != "admin" {
			httpx.Fail(w, r, http.StatusForbidden, "forbidden", "only platform administrators may change site roles", nil)
			return
		}
		if err := s.auth.AdminSetRole(actor.ID, targetID, *input.Role, input.Reason); err != nil {
			switch {
			case errors.Is(err, auth.ErrInvalidProfile):
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "role must be user or moderator", nil)
			case errors.Is(err, auth.ErrForbidden):
				httpx.Fail(w, r, http.StatusForbidden, "forbidden", "role change is not allowed", nil)
			case errors.Is(err, auth.ErrUnauthorized):
				httpx.Fail(w, r, http.StatusNotFound, "not_found", "user not found", nil)
			default:
				slog.Error("admin role update failed", "target", targetID, "error", err)
				httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "role update failed", nil)
			}
			return
		}
		slog.Info("admin role changed", "target", targetID, "role", *input.Role, "actor", actor.ID, "reason", input.Reason)
	} else {
		if err := s.auth.AdminSetActive(actor.ID, targetID, *input.IsActive, input.Reason); err != nil {
			if errors.Is(err, auth.ErrForbidden) {
				httpx.Fail(w, r, http.StatusForbidden, "forbidden", "account cannot be managed by this administrator", nil)
			} else if errors.Is(err, auth.ErrUnauthorized) {
				httpx.Fail(w, r, http.StatusNotFound, "not_found", "user not found", nil)
			} else {
				slog.Error("admin account state update failed", "target", targetID, "error", err)
				httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "account state update failed", nil)
			}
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

// driveMe provisions the authenticated user's personal drive without exposing
// the former node/version model.
func (s *Server) driveMe(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	drive, err := s.storageService.EnsureUserDrive(r.Context(), u.ID, u.DisplayName)
	if err != nil {
		httpx.Fail(w, r, http.StatusInternalServerError, "storage_error", "drive unavailable", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, drive)
}

func (s *Server) writeStorageError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, storage.ErrDriveRevisionConflict):
		httpx.Fail(w, r, http.StatusConflict, "drive_revision_conflict", "the drive changed; refresh and retry", nil)
	case errors.Is(err, storage.ErrDriveOperationConflict):
		httpx.Fail(w, r, http.StatusConflict, "operation_id_conflict", "operationId was already used for a different operation", nil)
	case errors.Is(err, storage.ErrTreeCollision):
		httpx.Fail(w, r, http.StatusConflict, "path_exists", "the destination already contains an entry with this name", nil)
	case errors.Is(err, storage.ErrTreeCycle):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_destination", "a directory cannot be copied or moved into itself", nil)
	case errors.Is(err, storage.ErrShareLimit):
		httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "share exceeds the download limit", nil)
	}
	if errors.Is(err, storage.ErrDriveRevisionConflict) || errors.Is(err, storage.ErrDriveOperationConflict) || errors.Is(err, storage.ErrTreeCollision) || errors.Is(err, storage.ErrTreeCycle) || errors.Is(err, storage.ErrShareLimit) {
		return
	}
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
