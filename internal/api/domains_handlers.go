package api

import (
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/audit"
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
	s.auditLog.Record(audit.SourceTeam, "team_create", u.ID, "domain", team.ID.String(), "create team", "", map[string]any{"after": team})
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
	memberTeams := s.domainService.TeamsForUser(u.ID)
	memberOf := make(map[uuid.UUID]domain.Role, len(memberTeams))
	seen := map[uuid.UUID]struct{}{}
	items := make([]domain.Domain, 0)
	add := func(team domain.Domain, role domain.Role, isMember bool) {
		if _, duplicate := seen[team.ID]; duplicate {
			return
		}
		if needle != "" && !strings.Contains(strings.ToLower(team.Name), needle) && !strings.Contains(strings.ToLower(team.Description), needle) {
			return
		}
		switch scope {
		case "joined":
			if !isMember {
				return
			}
		case "owned":
			if !isMember || role != domain.RoleOwner {
				return
			}
		}
		seen[team.ID] = struct{}{}
		items = append(items, s.domainService.TeamView(team, u.ID))
	}
	for _, team := range memberTeams {
		role, _ := s.domainService.RoleIn(team.ID, u.ID)
		memberOf[team.ID] = role
		add(team, role, true)
	}
	if scope == "all" {
		for _, team := range s.domainService.PublicTeams() {
			add(team, memberOf[team.ID], false)
		}
	}
	httpx.Write(w, r, http.StatusOK, resourcePage(r, items, 30))
}

// patchTeam updates the team profile (owner/super_admin) or join policy
// (admins and above).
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
	if decode(r, &input) != nil || len(input.Reason) > 2048 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid team update", nil)
		return
	}
	update := domain.TeamUpdate{
		Name: input.Name, Description: input.Description,
		IconURL: input.IconURL, IsPublic: input.IsPublic,
	}
	if input.JoinType != nil {
		joinType := domain.JoinType(*input.JoinType)
		update.JoinType = &joinType
	}
	team, err := s.domainService.UpdateTeam(u.ID, teamID, update)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.auditLog.Record(audit.SourceTeam, "team_update", u.ID, "domain", teamID.String(), "update team", input.Reason, map[string]any{"after": team})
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
	if err := s.domainService.RemoveMember(u.ID, teamID, userID, input.Reason, input.AlsoBlacklist); err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	slog.Info("team member removed", "teamId", teamID, "userId", userID,
		"actor", u.ID, "alsoBlacklist", input.AlsoBlacklist)
	s.auditLog.Record(audit.SourceTeam, "member_remove", u.ID, "domain", teamID.String(), "remove team member", input.Reason, map[string]any{"userId": userID, "blacklisted": input.AlsoBlacklist})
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
	entries, err := s.domainService.Blacklists(u.ID, teamID)
	if err != nil {
		s.writeDomainError(w, r, err)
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
	if err := s.domainService.Blacklist(teamID, u.ID, input.UserID, input.Reason); err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	slog.Info("team blacklist added", "teamId", teamID, "userId", input.UserID, "actor", u.ID)
	s.auditLog.Record(audit.SourceTeam, "blacklist_add", u.ID, "domain", teamID.String(), "blacklist user", input.Reason, map[string]any{"userId": input.UserID})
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
	if err := s.domainService.Unblacklist(u.ID, teamID, userID, input.Reason); err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	slog.Info("team blacklist removed", "teamId", teamID, "userId", userID, "actor", u.ID)
	s.auditLog.Record(audit.SourceTeam, "blacklist_remove", u.ID, "domain", teamID.String(), "remove blacklist entry", input.Reason, map[string]any{"userId": userID})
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
		if err := s.domainService.Withdraw(u.ID, contestID, input.Reason); err != nil {
			s.writeDomainError(w, r, err)
			return
		}
		s.auditLog.Record(audit.SourceContest, "contest_withdraw", u.ID, "contest", contestID.String(), "withdraw from contest", input.Reason, nil)
		httpx.Write(w, r, http.StatusOK, domain.RegisterRecord{Registered: false})
		return
	}
	if err := s.domainService.Register(u.ID, contestID, ""); err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.auditLog.Record(audit.SourceContest, "contest_register", u.ID, "contest", contestID.String(), "register for contest", input.Reason, nil)
	httpx.Write(w, r, http.StatusOK, domain.RegisterRecord{Registered: true})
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
		AllowPermissions []string    `json:"allowPermissions"`
		DenyPermissions  []string    `json:"denyPermissions"`
		UserID           uuid.UUID   `json:"userId"`
		Role             domain.Role `json:"role"`
		JoinedAt         time.Time   `json:"-"`
		Name             string      `json:"displayName,omitempty"`
	}
	items := make([]memberView, 0)
	members := s.domainService.Members(teamID)
	ids := make([]uuid.UUID, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	overrides := s.domainService.OverridesForUsers(teamID, ids)
	for userID, role := range members {
		items = append(items, memberView{UserID: userID, Role: role, Name: s.auth.DisplayName(userID), AllowPermissions: overrides[userID].AllowPermissions, DenyPermissions: overrides[userID].DenyPermissions})
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
}

// domainUsers 后台权限页的数据源：域内用户目录，支持 q 搜索（显示名/
// 邮箱子串，服务端过滤）与 offset 分页。team 域 = 团队成员目录；全域
// 需要平台管理员或域成员（与团队成员列表同门槛）。
func (s *Server) domainUsers(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	domainID, err := uuid.Parse(chi.URLParam(r, "domainId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domain id", nil)
		return
	}
	if !s.domainService.IsMember(domainID, u.ID) && !s.domainService.IsPlatformAdmin(u.ID) {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "domain membership is required", nil)
		return
	}
	needle := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	page, pageSize := parsePageParams(r, 50, 100)

	type row struct {
		UserID      uuid.UUID   `json:"userId"`
		Role        domain.Role `json:"role"`
		DisplayName string      `json:"displayName"`
		Email       string      `json:"email,omitempty"`
		JoinedAt    time.Time   `json:"joinedAt"`
	}
	rows := make([]row, 0)
	for userID, role := range s.domainService.Members(domainID) {
		name := s.auth.DisplayName(userID)
		email := s.auth.Email(userID)
		if needle != "" &&
			!strings.Contains(strings.ToLower(name), needle) &&
			!strings.Contains(strings.ToLower(email), needle) {
			continue
		}
		rows = append(rows, row{
			UserID: userID, Role: role, DisplayName: name, Email: email,
			JoinedAt: time.Time{},
		})
	}
	// 稳定排序按显示名，避免 map 迭代序抖动。
	sort.Slice(rows, func(i, j int) bool { return rows[i].DisplayName < rows[j].DisplayName })
	total := len(rows)
	start := (page - 1) * pageSize
	if start >= total {
		rows = []row{}
	} else {
		end := start + pageSize
		if end > total {
			end = total
		}
		rows = rows[start:end]
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"items": rows, "total": total, "page": page, "pageSize": pageSize,
	})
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
	s.auditLog.Record(audit.SourcePermissions, "member_role_update", u.ID, "domain", teamID.String(), "change team member role", input.Reason, map[string]any{"userId": input.UserID, "role": role})
	httpx.Write(w, r, http.StatusCreated, map[string]any{"userId": input.UserID, "role": role})
}

// ---------------------------------------------------------------------------
// Domain directory endpoints.

func (s *Server) listDomains(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": s.domainService.ListDomains(u.ID)})
}

func (s *Server) homepageProfile(w http.ResponseWriter, r *http.Request) {
	profile, err := s.domainService.DomainProfile(s.optionalViewerID(r), domain.GlobalDomainID)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, profile)
}

func (s *Server) domainProfile(w http.ResponseWriter, r *http.Request) {
	// This generic domain route requires login; the service also enforces
	// team membership and personal-profile visibility.
	u := s.optionalViewerID(r)
	domainID, err := parseDomainID(chi.URLParam(r, "domainId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domain id", nil)
		return
	}
	profile, err := s.domainService.DomainProfile(u, domainID)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, profile)
}

// patchDomainProfile updates the domain homepage markdown intro (and, for
// team/personal domains, the icon).  Tier rules live in the service:
// root = platform admin + description/countdowns; team = owner/super_admin;
// personal = the owner user.
func (s *Server) patchDomainProfile(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	domainID, err := parseDomainID(chi.URLParam(r, "domainId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domain id", nil)
		return
	}
	var input struct {
		Description *string             `json:"description"`
		IconURL     *string             `json:"iconUrl"`
		Countdowns  *[]domain.Countdown `json:"countdowns"`
		Reason      string              `json:"reason"`
	}
	if decode(r, &input) != nil || len(input.Reason) > 2048 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid domain profile request", nil)
		return
	}
	if input.Description == nil && input.IconURL == nil && input.Countdowns == nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "description, iconUrl or countdowns is required", nil)
		return
	}
	profile, err := s.domainService.UpdateDomainProfile(u.ID, domainID, domain.DomainProfileInput{
		Description: input.Description, IconURL: input.IconURL, Countdowns: input.Countdowns, Reason: input.Reason,
	})
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	slog.Info("domain profile updated", "domainId", domainID, "actor", u.ID)
	s.auditLog.Record(audit.SourceTeam, "domain_profile_update", u.ID, "domain", domainID.String(), "update domain profile", input.Reason, map[string]any{"after": profile})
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
	var domainFilter *uuid.UUID
	if id, ok := optionalDomainID(r, "domainId"); ok {
		domainFilter = &id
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
		FreezeMinutes            *int                    `json:"freezeMinutes"`
		PenaltyMinutes           *int                    `json:"penaltyMinutes"`
		PenaltyMode              string                  `json:"penaltyMode"`
		Description              string                  `json:"description"`
		HideScoreboard           bool                    `json:"hideScoreboard"`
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
	if err := s.validateContestProblems(u.ID, input.Problems, nil); err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	created, err := s.domainService.CreateContest(u.ID, domain.ContestInput{
		DomainID: domainID, Name: input.Name, Slug: input.Slug,
		StartsAt: input.StartsAt, EndsAt: input.EndsAt,
		Format:         domain.ContestFormat(input.Format),
		Visibility:     domain.ContestVisibility(input.Visibility),
		Participation:  domain.ContestParticipation(input.Participation),
		FreezeMinutes:  contestRuleDefault(input.Format, input.FreezeMinutes, 60),
		PenaltyMinutes: contestRuleDefault(input.Format, input.PenaltyMinutes, 20),
		PenaltyMode:    input.PenaltyMode, Description: input.Description, HideScoreboard: input.HideScoreboard,
		MaxSubmissionsPerProblem: input.MaxSubmissionsPerProblem,
		Problems:                 input.Problems,
	})
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.auditLog.Record(audit.SourceContest, "contest_create", u.ID, "contest", created.ID.String(), "create contest", "", map[string]any{"after": created})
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
	access, err := s.domainService.ContestAccess(u.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	if !access.ReadProblems {
		contest.Problems = []domain.ContestProblem{}
	}
	httpx.Write(w, r, http.StatusOK, struct {
		domain.Contest
		Permissions domain.ContestAccess `json:"permissions"`
	}{contest, access})
}

func (s *Server) updateContest(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return
	}
	var input struct {
		Name                     *string                      `json:"name"`
		StartsAt                 *time.Time                   `json:"startsAt"`
		EndsAt                   *time.Time                   `json:"endsAt"`
		FreezeMinutes            *int                         `json:"freezeMinutes"`
		PenaltyMinutes           *int                         `json:"penaltyMinutes"`
		MaxSubmissionsPerProblem *int                         `json:"maxSubmissionsPerProblem"`
		Description              *string                      `json:"description"`
		Format                   *domain.ContestFormat        `json:"format"`
		Participation            *domain.ContestParticipation `json:"participation"`
		PenaltyMode              *string                      `json:"penaltyMode"`
		HideScoreboard           *bool                        `json:"hideScoreboard"`
		Problems                 *[]domain.ContestProblem     `json:"problems"`
		Reason                   string                       `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest update", nil)
		return
	}
	if input.Problems != nil {
		current, ok := s.domainService.Contest(contestID)
		access, err := s.domainService.ContestAccess(u.ID, contestID, time.Now().UTC())
		if !ok || err != nil || !access.Manage {
			s.writeDomainError(w, r, domain.ErrForbidden)
			return
		}
		if err := s.validateContestProblems(u.ID, *input.Problems, current.Problems); err != nil {
			s.writeDomainError(w, r, err)
			return
		}
	}
	updated, err := s.domainService.UpdateContest(u.ID, contestID, domain.ContestUpdate{
		Name: input.Name, StartsAt: input.StartsAt, EndsAt: input.EndsAt,
		FreezeMinutes: input.FreezeMinutes, PenaltyMinutes: input.PenaltyMinutes,
		MaxSubmissionsPerProblem: input.MaxSubmissionsPerProblem, Reason: input.Reason,
		Description: input.Description, Format: input.Format, Participation: input.Participation,
		PenaltyMode: input.PenaltyMode, HideScoreboard: input.HideScoreboard, Problems: input.Problems,
	})
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.auditLog.Record(audit.SourceContest, "contest_update", u.ID, "contest", contestID.String(), "update contest", input.Reason, map[string]any{"after": updated})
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
	s.auditLog.Record(audit.SourceContest, "contest_delete", u.ID, "contest", contestID.String(), "hide contest", input.Reason, nil)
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
	s.auditLog.Record(audit.SourceContest, "contest_expose", u.ID, "contest", contestID.String(), "change contest exposure", input.Reason, map[string]any{"after": updated})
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
