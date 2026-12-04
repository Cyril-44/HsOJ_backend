package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	teamModel "hsoj/internal/team"
)

// Team and site handlers.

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
	joinType := teamModel.JoinType(input.JoinType)
	if joinType == "" {
		joinType = teamModel.JoinOpen
	}
	isPublic := true
	if input.IsPublic != nil {
		isPublic = *input.IsPublic
	}
	team, err := s.teamService.CreateTeam(u.ID, teamModel.TeamInput{
		Name: input.Name, Slug: input.Slug, Description: input.Description,
		IsPublic: isPublic, JoinType: joinType,
	})
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, team)
}

func (s *Server) listTeams(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = "all"
	}
	if scope != "all" && scope != "joined" && scope != "owned" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "scope must be all, joined or owned", nil)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(query) > 128 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "q must be at most 128 characters", nil)
		return
	}
	needle := strings.ToLower(query)
	memberTeams := s.teamService.TeamsForUser(u.ID)
	memberOf := make(map[uuid.UUID]teamModel.Role, len(memberTeams))
	seen := map[uuid.UUID]struct{}{}
	items := make([]teamModel.Team, 0)
	add := func(item teamModel.Team, role teamModel.Role, isMember bool) {
		if _, duplicate := seen[item.ID]; duplicate {
			return
		}
		if needle != "" && !strings.Contains(strings.ToLower(item.Name), needle) && !strings.Contains(strings.ToLower(item.Description), needle) {
			return
		}
		switch scope {
		case "joined":
			if !isMember {
				return
			}
		case "owned":
			if !isMember || role != teamModel.RoleOwner {
				return
			}
		}
		seen[item.ID] = struct{}{}
		items = append(items, s.teamService.TeamView(item, u.ID))
	}
	for _, team := range memberTeams {
		role, _ := s.teamService.RoleIn(team.ID, u.ID)
		memberOf[team.ID] = role
		add(team, role, true)
	}
	if scope == "all" {
		for _, team := range s.teamService.PublicTeams() {
			add(team, memberOf[team.ID], false)
		}
	}
	httpx.Write(w, r, http.StatusOK, resourcePage(r, items, 30))
}

// patchTeam updates discovery and join policy. Content uses the history-backed
// /profile endpoint.
func (s *Server) patchTeam(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team id", nil)
		return
	}
	var input struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		IconURL     *string `json:"iconUrl"`
		IsPublic    *bool   `json:"isPublic"`
		JoinType    *string `json:"joinType"`
		Reason      string  `json:"reason"`
	}
	if decode(r, &input) != nil || len(input.Reason) > 2048 || input.Name != nil || input.Description != nil || input.IconURL != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team update", nil)
		return
	}
	update := teamModel.TeamUpdate{
		IsPublic: input.IsPublic,
	}
	if input.JoinType != nil {
		joinType := teamModel.JoinType(*input.JoinType)
		update.JoinType = &joinType
	}
	team, err := s.teamService.UpdateTeam(u.ID, teamID, update)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, team)
}

// removeTeamMember removes a member; alsoBlacklist writes the permanent
// join blacklist in the same action.
func (s *Server) removeTeamMember(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team id", nil)
		return
	}
	userID, err := uuid.Parse(chi.URLParam(r, "userId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid user id", nil)
		return
	}
	var input struct {
		Reason        string `json:"reason"`
		AlsoBlacklist bool   `json:"alsoBlacklist"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "reason is required", nil)
		return
	}
	if err := s.teamService.RemoveMember(u.ID, teamID, userID, input.Reason, input.AlsoBlacklist); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"removed": true})
}

// listBlacklist returns the team blacklist for admins and above.
func (s *Server) listBlacklist(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team id", nil)
		return
	}
	entries, err := s.teamService.Blacklists(u.ID, teamID)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	type entryView struct {
		UserID      string    `json:"userId"`
		DisplayName string    `json:"displayName,omitempty"`
		Reason      string    `json:"reason"`
		CreatedBy   string    `json:"createdBy"`
		CreatedAt   time.Time `json:"createdAt"`
	}
	items := make([]entryView, 0, len(entries))
	for _, entry := range entries {
		items = append(items, entryView{
			UserID: entry.UserID.String(), DisplayName: s.auth.DisplayName(entry.UserID),
			Reason: entry.Reason, CreatedBy: entry.AddedBy.String(), CreatedAt: entry.CreatedAt,
		})
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
}

// addBlacklist permanently bans a user from joining and clears pending
// join requests.
func (s *Server) addBlacklist(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team id", nil)
		return
	}
	var input struct {
		UserID uuid.UUID `json:"userId"`
		Reason string    `json:"reason"`
	}
	if decode(r, &input) != nil || input.UserID == uuid.Nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "userId and reason are required", nil)
		return
	}
	if err := s.teamService.Blacklist(teamID, u.ID, input.UserID, input.Reason); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"blacklisted": true})
}

// removeBlacklist lifts a permanent join ban.
func (s *Server) removeBlacklist(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team id", nil)
		return
	}
	userID, err := uuid.Parse(chi.URLParam(r, "userId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid user id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "reason is required", nil)
		return
	}
	if err := s.teamService.Unblacklist(u.ID, teamID, userID, input.Reason); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"blacklisted": false})
}

// contestRegister registers or withdraws (withdrawn=true) the caller.
func (s *Server) contestRegister(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	var input struct {
		Withdrawn bool   `json:"withdrawn"`
		Reason    string `json:"reason"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "a non-empty reason is required", nil)
		return
	}
	if input.Withdrawn {
		if err := s.teamService.Withdraw(u.ID, contestID, input.Reason); err != nil {
			s.writeTeamError(w, r, err)
			return
		}
		httpx.Write(w, r, http.StatusOK, map[string]bool{"registered": false})
		return
	}
	if err := s.teamService.Register(u.ID, contestID); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]bool{"registered": true})
}

func (s *Server) addTeamMember(w http.ResponseWriter, r *http.Request) {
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
	role := teamModel.RoleMember
	if input.Role != "" {
		role = teamModel.Role(input.Role)
	}
	if err := s.teamService.ChangeMemberRole(u.ID, teamID, input.UserID, role); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, map[string]any{"userId": input.UserID, "role": role})
}

func (s *Server) homepageProfile(w http.ResponseWriter, r *http.Request) {
	profile, err := s.teamService.SiteHomepage()
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, profile)
}

func (s *Server) updateHomepage(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Description *string                `json:"description"`
		Countdowns  *[]teamModel.Countdown `json:"countdowns"`
		Reason      string                 `json:"reason"`
	}
	if decode(r, &input) != nil || input.Description == nil && input.Countdowns == nil || strings.TrimSpace(input.Reason) == "" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid homepage update", nil)
		return
	}
	current, err := s.teamService.SiteHomepage()
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	if input.Description != nil {
		current.Description = *input.Description
	}
	if input.Countdowns != nil {
		current.Countdowns = *input.Countdowns
	}
	updated, err := s.teamService.UpdateSiteHomepage(u.ID, current, input.Reason)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, updated)
}

func (s *Server) teamProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		u := s.optionalViewerID(r)
		teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "invalid team id", nil)
			return
		}
		profile, err := s.teamService.TeamProfile(u, teamID)
		if err != nil {
			s.writeTeamError(w, r, err)
			return
		}
		httpx.Write(w, r, http.StatusOK, profile)
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid team id", nil)
		return
	}
	var input struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		IconURL     *string `json:"iconUrl"`
		Reason      string  `json:"reason"`
	}
	if decode(r, &input) != nil || input.Name == nil && input.Description == nil && input.IconURL == nil || strings.TrimSpace(input.Reason) == "" {
		httpx.Fail(w, r, 400, "invalid_input", "invalid team profile update", nil)
		return
	}
	current, err := s.teamService.TeamProfile(u.ID, teamID)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	profile := teamModel.TeamProfileContent{Name: current.Name, Description: current.Description, IconURL: current.IconURL}
	if input.Name != nil {
		profile.Name = *input.Name
	}
	if input.Description != nil {
		profile.Description = *input.Description
	}
	if input.IconURL != nil {
		profile.IconURL = *input.IconURL
	}
	updated, err := s.teamService.UpdateTeamProfile(u.ID, teamID, profile, input.Reason)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, updated)
}

func (s *Server) teamMe(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid team id", nil)
		return
	}
	role, isMember := s.teamService.RoleIn(teamID, u.ID)
	overrides := s.teamService.OverridesFor(teamID, u.ID, false)
	var roleValue *string
	if isMember {
		value := string(role)
		roleValue = &value
	}
	httpx.Write(w, r, 200, map[string]any{"teamId": teamID, "isMember": isMember, "role": roleValue, "allowPermissions": overrides.AllowPermissions, "denyPermissions": overrides.DenyPermissions})
}

func (s *Server) teamUsers(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	teamID, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid team id", nil)
		return
	}
	page, size := parsePageParams(r, 50, 100)
	result, err := s.teamService.ListMembersPage(r.Context(), u.ID, teamID, r.URL.Query().Get("q"), teamModel.Role(r.URL.Query().Get("role")), page, size)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, result)
}

func (s *Server) teamHistory(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "teamId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid team id", nil)
		return
	}
	page, size := parsePageParams(r, 20, 100)
	items, total, err := s.teamService.TeamProfileHistory(u.ID, id, page, size)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
}

func (s *Server) teamHistoryDetail(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, e1 := uuid.Parse(chi.URLParam(r, "teamId"))
	rev, e2 := uuid.Parse(chi.URLParam(r, "revisionId"))
	if e1 != nil || e2 != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid team history id", nil)
		return
	}
	item, err := s.teamService.TeamProfileHistoryDetail(u.ID, id, rev)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, item)
}

func (s *Server) restoreTeamHistory(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, e1 := uuid.Parse(chi.URLParam(r, "teamId"))
	rev, e2 := uuid.Parse(chi.URLParam(r, "revisionId"))
	var input struct {
		Reason string `json:"reason"`
	}
	if e1 != nil || e2 != nil || decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid team history restore", nil)
		return
	}
	item, err := s.teamService.RestoreTeamProfile(u.ID, id, rev, input.Reason)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, item)
}

func (s *Server) teamBatchPermissions(w http.ResponseWriter, r *http.Request) {
	s.batchTeamOrSitePermissions(w, r, false)
}
func (s *Server) siteBatchPermissions(w http.ResponseWriter, r *http.Request) {
	s.batchTeamOrSitePermissions(w, r, true)
}
func (s *Server) batchTeamOrSitePermissions(w http.ResponseWriter, r *http.Request, site bool) {
	u, _ := s.auth.ContextUser(r.Context())
	scopeID := uuid.Nil
	scope := "site"
	if !site {
		var err error
		scopeID, err = uuid.Parse(chi.URLParam(r, "teamId"))
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "invalid team id", nil)
			return
		}
		scope = "team"
	}
	var input struct {
		Updates []struct {
			UserID uuid.UUID `json:"userId"`
			Allow  []string  `json:"allow"`
			Deny   []string  `json:"deny"`
			Clear  []string  `json:"clear"`
		} `json:"updates"`
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid permissions request", nil)
		return
	}
	updates := make([]teamModel.BatchPermissionUpdate, 0, len(input.Updates))
	for _, item := range input.Updates {
		updates = append(updates, teamModel.BatchPermissionUpdate{UserID: item.UserID, Allow: item.Allow, Deny: item.Deny, Clear: item.Clear})
	}
	views, err := s.teamService.BatchUpdatePermissions(u.ID, scopeID, scope, updates, input.Reason)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": views})
}

func (s *Server) listContests(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	query := teamModel.ContestListQuery{
		ProblemSlug: strings.ToLower(strings.TrimSpace(r.URL.Query().Get("problemSlug"))),
		Q:           r.URL.Query().Get("q"), Sort: r.URL.Query().Get("sort"),
		Order: r.URL.Query().Get("order"), Cursor: r.URL.Query().Get("cursor"),
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if limit, err := strconv.Atoi(raw); err == nil {
			query.Limit = limit
		}
	}
	if r.URL.Query().Get("page") != "" || r.URL.Query().Get("pageSize") != "" {
		query.Page, query.PageSize = parsePageParams(r, 50, 100)
	}
	var teamFilter *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("teamId")); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid teamId", nil)
			return
		}
		teamFilter = &id
	}
	for name, target := range map[string]*uuid.UUID{"ownerId": &query.OwnerID, "participantId": &query.ParticipantID} {
		raw := r.URL.Query().Get(name)
		if raw == "" {
			continue
		}
		parsed, err := uuid.Parse(raw)
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid "+name, nil)
			return
		}
		*target = parsed
	}
	page, err := s.teamService.ListContests(u.ID, query, teamFilter)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, page)
}

func (s *Server) createContest(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Grants                   []teamModel.ContestGrant   `json:"grants"`
		TeamID                   string                     `json:"teamId"`
		Name                     string                     `json:"name"`
		Slug                     string                     `json:"slug"`
		StartsAt                 time.Time                  `json:"startsAt"`
		EndsAt                   time.Time                  `json:"endsAt"`
		Format                   string                     `json:"format"`
		FreezeMinutes            *int                       `json:"freezeMinutes"`
		PenaltyMinutes           *int                       `json:"penaltyMinutes"`
		PenaltyMode              string                     `json:"penaltyMode"`
		Description              string                     `json:"description"`
		MaxSubmissionsPerProblem int                        `json:"maxSubmissionsPerProblem"`
		Problems                 []teamModel.ContestProblem `json:"problems"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest request", nil)
		return
	}
	teamID := uuid.Nil
	if strings.TrimSpace(input.TeamID) != "" {
		parsed, parseErr := uuid.Parse(strings.TrimSpace(input.TeamID))
		if parseErr != nil || parsed == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid teamId", nil)
			return
		}
		teamID = parsed
	}
	problemIDs, err := s.validateContestProblems(u.ID, input.Problems, nil)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	created, err := s.teamService.CreateContest(u.ID, teamModel.ContestInput{
		TeamID: teamID, Name: input.Name, Slug: input.Slug, Grants: input.Grants,
		StartsAt: input.StartsAt, EndsAt: input.EndsAt,
		Format:         teamModel.ContestFormat(input.Format),
		FreezeMinutes:  contestRuleDefault(input.Format, input.FreezeMinutes, 60),
		PenaltyMinutes: contestRuleDefault(input.Format, input.PenaltyMinutes, 20),
		PenaltyMode:    input.PenaltyMode, Description: input.Description,
		MaxSubmissionsPerProblem: input.MaxSubmissionsPerProblem,
		Problems:                 input.Problems, AuthorizedProblemIDs: problemIDs,
	})
	if err != nil {
		s.writeTeamError(w, r, err)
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
	contest, ok := s.teamService.Contest(contestID)
	if !ok || contest.DeletedAt != nil {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest not found", nil)
		return
	}
	baselineView := s.teamService.CanViewContest(u.ID, contest)
	catalogOnly := !baselineView && s.teamService.CanViewCatalog(u.ID, teamModel.PermContestViewAll)
	if !baselineView && !catalogOnly {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest not found", nil)
		return
	}
	now := time.Now().UTC()
	var access teamModel.ContestAccess
	if baselineView {
		access, err = s.teamService.ContestAccess(u.ID, contestID, now)
		if err != nil {
			s.writeTeamError(w, r, err)
			return
		}
	}
	if catalogOnly || !access.ReadProblems && now.Before(contest.EndsAt) {
		contest.Problems = []teamModel.ContestProblem{}
	}
	serialized, err := json.Marshal(contest)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	response := map[string]json.RawMessage{}
	if err = json.Unmarshal(serialized, &response); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	permissions, err := json.Marshal(access)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	response["permissions"] = permissions
	httpx.Write(w, r, http.StatusOK, response)
}

func (s *Server) updateContest(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	var input struct {
		ExpectedRevision         int                         `json:"expectedRevision"`
		Name                     *string                     `json:"name"`
		StartsAt                 *time.Time                  `json:"startsAt"`
		EndsAt                   *time.Time                  `json:"endsAt"`
		FreezeMinutes            *int                        `json:"freezeMinutes"`
		PenaltyMinutes           *int                        `json:"penaltyMinutes"`
		MaxSubmissionsPerProblem *int                        `json:"maxSubmissionsPerProblem"`
		Description              *string                     `json:"description"`
		Format                   *teamModel.ContestFormat    `json:"format"`
		PenaltyMode              *string                     `json:"penaltyMode"`
		Problems                 *[]teamModel.ContestProblem `json:"problems"`
		Reason                   string                      `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest update", nil)
		return
	}
	if input.ExpectedRevision < 1 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "expectedRevision is required", nil)
		return
	}
	var authorizedProblemIDs map[string]uuid.UUID
	if input.Problems != nil {
		current, ok := s.teamService.Contest(contestID)
		access, err := s.teamService.ContestAccess(u.ID, contestID, time.Now().UTC())
		if !ok || err != nil || !access.Manage {
			s.writeTeamError(w, r, teamModel.ErrForbidden)
			return
		}
		problemIDs, err := s.validateContestProblems(u.ID, *input.Problems, current.Problems)
		if err != nil {
			s.writeTeamError(w, r, err)
			return
		}
		authorizedProblemIDs = problemIDs
	}
	updated, err := s.teamService.UpdateContest(u.ID, contestID, teamModel.ContestUpdate{
		ExpectedRevision: input.ExpectedRevision,
		Name:             input.Name, StartsAt: input.StartsAt, EndsAt: input.EndsAt,
		FreezeMinutes: input.FreezeMinutes, PenaltyMinutes: input.PenaltyMinutes,
		MaxSubmissionsPerProblem: input.MaxSubmissionsPerProblem, Reason: input.Reason,
		Description: input.Description, Format: input.Format,
		PenaltyMode: input.PenaltyMode, Problems: input.Problems, AuthorizedProblemIDs: authorizedProblemIDs,
	})
	if err != nil {
		s.writeTeamError(w, r, err)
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
	if err := s.teamService.DeleteContest(u.ID, contestID, input.Reason); err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true})
}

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
