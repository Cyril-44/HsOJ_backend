package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/platform/httpx"
)

// ---------------------------------------------------------------------------
// Team domains (unified model).  POST /teams creates a kind='team' domain —
// the legacy workspace-team registry stays service-internal for judge team
// subjects only.

func (s *Server) createTeamDomain(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Name        string `json:"name"`
		Slug        string `json:"slug"`
		Description string `json:"description"`
		IsPublic    *bool  `json:"isPublic"`
		JoinType    string `json:"joinType"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team request", nil)
		return
	}
	joinType := domain.JoinType(input.JoinType)
	if joinType == "" {
		joinType = domain.JoinOpen
	}
	isPublic := true
	if input.IsPublic != nil {
		isPublic = *input.IsPublic
	}
	team, err := s.domainService.CreateTeam(u.ID, domain.TeamInput{
		Name: input.Name, Slug: input.Slug, Description: input.Description,
		IsPublic: isPublic, JoinType: joinType,
	})
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, team)
}

func (s *Server) listTeams(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	seen := map[uuid.UUID]struct{}{}
	items := make([]domain.Domain, 0)
	for _, team := range s.domainService.TeamsForUser(u.ID) {
		seen[team.ID] = struct{}{}
		items = append(items, team)
	}
	for _, team := range s.domainService.PublicTeams() {
		if _, duplicate := seen[team.ID]; duplicate {
			continue
		}
		seen[team.ID] = struct{}{}
		items = append(items, team)
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) domainTeamMembers(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team id", nil)
		return
	}
	if !s.domainService.IsMember(teamID, u.ID) && !s.domainService.IsPlatformAdmin(u.ID) {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "team membership is required", nil)
		return
	}
	type memberView struct {
		UserID   uuid.UUID   `json:"userId"`
		Role     domain.Role `json:"role"`
		JoinedAt time.Time   `json:"-"`
		Name     string      `json:"displayName,omitempty"`
	}
	items := make([]memberView, 0)
	for userID, role := range s.domainService.Members(teamID) {
		items = append(items, memberView{UserID: userID, Role: role, Name: s.auth.DisplayName(userID)})
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) addDomainTeamMember(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team id", nil)
		return
	}
	var input struct {
		UserID uuid.UUID `json:"userId"`
		Role   string    `json:"role,omitempty"`
		Reason string    `json:"reason"`
	}
	if decode(r, &input) != nil || input.UserID == uuid.Nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "userId is required", nil)
		return
	}
	role := domain.RoleMember
	if input.Role != "" {
		role = domain.Role(input.Role)
	}
	if err := s.domainService.ChangeMemberRole(u.ID, teamID, input.UserID, role); err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"userId": input.UserID, "role": role})
}

// ---------------------------------------------------------------------------
// Domain directory endpoints.

func (s *Server) listDomains(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": s.domainService.ListDomains(u.ID)})
}

func (s *Server) domainProfile(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	domainID, err := parseDomainID(chi.URLParam(r, "domainId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domain id", nil)
		return
	}
	profile, err := s.domainService.DomainProfile(u.ID, domainID)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, profile)
}

// domainMe reports the caller's standing inside one domain: role plus the
// effective allow/deny override bitmaps (domain scope and global scope).
func (s *Server) domainMe(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	domainID, err := parseDomainID(chi.URLParam(r, "domainId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domain id", nil)
		return
	}
	role, isMember := s.domainService.RoleIn(domainID, u.ID)
	domainOverrides := s.domainService.OverridesFor(domainID, u.ID, false)
	globalOverrides := s.domainService.OverridesFor(domainID, u.ID, true)
	var roleValue *string
	if isMember {
		value := string(role)
		roleValue = &value
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"domainId": domainID, "isMember": isMember, "role": roleValue,
		"allowPermissions": domainOverrides.AllowPermissions, "denyPermissions": domainOverrides.DenyPermissions,
		"globalAllowPermissions": globalOverrides.AllowPermissions, "globalDenyPermissions": globalOverrides.DenyPermissions,
	})
}

// ---------------------------------------------------------------------------
// Contests: CRUD, listing and global exposure.

func (s *Server) listContests(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	query := domain.ContestListQuery{
		Q: r.URL.Query().Get("q"), Sort: r.URL.Query().Get("sort"),
		Order: r.URL.Query().Get("order"), Cursor: r.URL.Query().Get("cursor"),
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if limit, err := strconv.Atoi(raw); err == nil {
			query.Limit = limit
		}
	}
	var domainFilter *uuid.UUID
	if id, ok := optionalDomainID(r, "domainId"); ok {
		domainFilter = &id
	}
	page, err := s.domainService.ListContests(u.ID, query, domainFilter)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, page)
}

func (s *Server) createContest(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		DomainID                 string                  `json:"domainId"`
		Name                     string                  `json:"name"`
		Slug                     string                  `json:"slug"`
		StartsAt                 time.Time               `json:"startsAt"`
		EndsAt                   time.Time               `json:"endsAt"`
		Format                   string                  `json:"format"`
		Visibility               string                  `json:"visibility"`
		Participation            string                  `json:"participation"`
		FreezeMinutes            int                     `json:"freezeMinutes"`
		PenaltyMinutes           int                     `json:"penaltyMinutes"`
		MaxSubmissionsPerProblem int                     `json:"maxSubmissionsPerProblem"`
		Problems                 []domain.ContestProblem `json:"problems"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest request", nil)
		return
	}
	domainID, err := parseDomainID(input.DomainID)
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domainId", nil)
		return
	}
	created, err := s.domainService.CreateContest(u.ID, domain.ContestInput{
		DomainID: domainID, Name: input.Name, Slug: input.Slug,
		StartsAt: input.StartsAt, EndsAt: input.EndsAt,
		Format:                   domain.ContestFormat(input.Format),
		Visibility:               domain.ContestVisibility(input.Visibility),
		Participation:            domain.ContestParticipation(input.Participation),
		FreezeMinutes:            input.FreezeMinutes,
		PenaltyMinutes:           input.PenaltyMinutes,
		MaxSubmissionsPerProblem: input.MaxSubmissionsPerProblem,
		Problems:                 input.Problems,
	})
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, created)
}

func (s *Server) getContest(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	contest, ok := s.domainService.Contest(contestID)
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest not found", nil)
		return
	}
	if !s.domainService.CanViewContest(u.ID, contest) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest not found", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, contest)
}

func (s *Server) updateContest(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	var input struct {
		Name                     *string    `json:"name"`
		StartsAt                 *time.Time `json:"startsAt"`
		EndsAt                   *time.Time `json:"endsAt"`
		FreezeMinutes            *int       `json:"freezeMinutes"`
		PenaltyMinutes           *int       `json:"penaltyMinutes"`
		MaxSubmissionsPerProblem *int       `json:"maxSubmissionsPerProblem"`
		Reason                   string     `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest update", nil)
		return
	}
	updated, err := s.domainService.UpdateContest(u.ID, contestID, domain.ContestUpdate{
		Name: input.Name, StartsAt: input.StartsAt, EndsAt: input.EndsAt,
		FreezeMinutes: input.FreezeMinutes, PenaltyMinutes: input.PenaltyMinutes,
		MaxSubmissionsPerProblem: input.MaxSubmissionsPerProblem, Reason: input.Reason,
	})
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, updated)
}

func (s *Server) deleteContest(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "reason is required", nil)
		return
	}
	if err := s.domainService.DeleteContest(u.ID, contestID, input.Reason); err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) exposeContest(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	var input struct {
		Exposed bool   `json:"exposed"`
		Reason  string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid expose request", nil)
		return
	}
	updated, err := s.domainService.ExposeContest(u.ID, contestID, input.Exposed, input.Reason)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, updated)
}

// ---------------------------------------------------------------------------
// Blog global exposure (platform admins).

func (s *Server) exposePost(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Exposed bool   `json:"exposed"`
		Reason  string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid expose request", nil)
		return
	}
	post, err := s.contentService.SetPostExposure(u.ID, chi.URLParam(r, "slug"), input.Exposed, input.Reason)
	if err != nil {
		s.writeContentError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"post": post})
}
