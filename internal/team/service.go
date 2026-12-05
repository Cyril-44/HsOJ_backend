// Package domain implements the unified tenant model: the global root domain,
// team domains, membership ranks, blacklists, join flows, the permission-bit
// evaluator and the anti-escalation rules for administrative mutations.  The
// entity and relation tables are in the `domain` schema in db/schema.sql.
package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/assetref"
)

var (
	ErrInvalidInput                = errors.New("invalid domain input")
	ErrNotFound                    = errors.New("domain resource not found")
	ErrForbidden                   = errors.New("permission denied")
	ErrBlacklisted                 = errors.New("user is blacklisted in this domain")
	ErrJoinClosed                  = errors.New("team does not accept joins")
	ErrRankInsufficient            = errors.New("actor rank is insufficient for this target")
	ErrPromotionRequiresSuperAdmin = errors.New("promotion to admin requires a super admin or owner")
	ErrOwnerTransferOnly           = errors.New("owner changes require the dedicated transfer flow")
	ErrConflictingMasks            = errors.New("allow and deny permissions overlap")
)

// IdentitySource supplies account-level facts the evaluator cannot decide on
// its own.  *auth.Service satisfies it.
type IdentitySource interface {
	IsAdmin(id uuid.UUID) bool
	IsActiveUser(id uuid.UUID) bool
	DisplayName(id uuid.UUID) string
}

type Role string

const (
	RoleMember     Role = "member"
	RoleAdmin      Role = "admin"
	RoleSuperAdmin Role = "super_admin"
	RoleOwner      Role = "owner"
)

func RoleRank(role Role) int {
	switch role {
	case RoleOwner:
		return 40
	case RoleSuperAdmin:
		return 30
	case RoleAdmin:
		return 20
	default:
		return 10
	}
}

type JoinType string

const (
	JoinOpen   JoinType = "open"
	JoinInvite JoinType = "invite"
	JoinClosed JoinType = "closed"
)

// Permission is a stable bit in persisted override values.
type Permission uint64

const (
	PermProblemCreate      Permission = 1 << 3
	PermContestCreate      Permission = 1 << 5
	PermDiscussionView     Permission = 1 << 7
	PermDiscussionCreate   Permission = 1 << 8
	PermDiscussionReply    Permission = 1 << 9
	PermDiscussionModerate Permission = 1 << 10
	PermBlogView           Permission = 1 << 11
	PermBlogCreate         Permission = 1 << 12
	PermBlogComment        Permission = 1 << 13
	PermBlogModerate       Permission = 1 << 14
	PermSubmissionCreate   Permission = 1 << 15
	PermTeamJoin           Permission = 1 << 16
	PermTeamManage         Permission = 1 << 17
	// Site-only administrator capabilities. These bits are persisted in the
	// existing user override rows and are never included in team-role baselines.
	PermAdminLogsView           Permission = 1 << 18
	PermAdminSubmissionsView    Permission = 1 << 19
	PermAdminTrashManage        Permission = 1 << 20
	PermAdminUsersManage        Permission = 1 << 21
	PermAdminRecaptchaManage    Permission = 1 << 22
	PermAdminTranslateManage    Permission = 1 << 23
	PermAdminProblemBanksManage Permission = 1 << 24
	// Resource-specific site manager grants use the former catalog-view bits
	// so existing moderator grants intentionally upgrade without a data migration.
	// They remain site-scoped and never become team-role permissions.
	PermProblemManageAll Permission = 1 << 25
	PermContestManageAll Permission = 1 << 26
)

var permissionCodes = map[string]Permission{
	"problem.create":     PermProblemCreate,
	"problem.manage_all": PermProblemManageAll,
	"contest.create":     PermContestCreate,
	"contest.manage_all": PermContestManageAll,
	"discussion.view":    PermDiscussionView, "discussion.create": PermDiscussionCreate,
	"discussion.reply": PermDiscussionReply, "discussion.moderate": PermDiscussionModerate,
	"blog.view": PermBlogView, "blog.create": PermBlogCreate,
	"blog.comment": PermBlogComment, "blog.moderate": PermBlogModerate,
	"submission.create": PermSubmissionCreate, "team.join": PermTeamJoin,
	"team.manage":                PermTeamManage,
	"admin.logs.view":            PermAdminLogsView,
	"admin.submissions.view":     PermAdminSubmissionsView,
	"admin.trash.manage":         PermAdminTrashManage,
	"admin.users.manage":         PermAdminUsersManage,
	"admin.recaptcha.manage":     PermAdminRecaptchaManage,
	"admin.translate.manage":     PermAdminTranslateManage,
	"admin.problem_banks.manage": PermAdminProblemBanksManage,
}

const adminPermissionMask Permission = PermAdminLogsView | PermAdminSubmissionsView | PermAdminTrashManage | PermAdminUsersManage | PermAdminRecaptchaManage | PermAdminTranslateManage | PermAdminProblemBanksManage
const siteResourceManagerPermissionMask Permission = PermProblemManageAll | PermContestManageAll

// AdminPermissionCodes is the stable ordered list exposed to clients.
var AdminPermissionCodes = []string{"admin.logs.view", "admin.submissions.view", "admin.trash.manage", "admin.users.manage", "admin.recaptcha.manage", "admin.translate.manage", "admin.problem_banks.manage"}

func ParsePermission(code string) (Permission, bool) {
	permission, ok := permissionCodes[strings.TrimSpace(code)]
	return permission, ok
}

// roleBaselines define real-domain roles (member ⊂ admin ⊂ super_admin ⊂ owner).
// Problem viewing, editing and ACL management are separate resource decisions.
var roleBaselines = map[Role]Permission{
	RoleMember: PermProblemCreate |
		PermSubmissionCreate | PermDiscussionView | PermDiscussionCreate | PermDiscussionReply |
		PermBlogView | PermBlogCreate | PermBlogComment | PermTeamJoin,
	RoleAdmin: PermProblemCreate | PermContestCreate | PermSubmissionCreate |
		PermDiscussionView | PermDiscussionCreate | PermDiscussionReply | PermDiscussionModerate |
		PermBlogView | PermBlogCreate | PermBlogComment | PermBlogModerate | PermTeamJoin,
	RoleSuperAdmin: PermProblemCreate | PermContestCreate | PermSubmissionCreate |
		PermDiscussionView | PermDiscussionCreate | PermDiscussionReply | PermDiscussionModerate |
		PermBlogView | PermBlogCreate | PermBlogComment | PermBlogModerate |
		PermTeamJoin | PermTeamManage,
	RoleOwner: PermProblemCreate |
		PermContestCreate |
		PermDiscussionView | PermDiscussionCreate | PermDiscussionReply | PermDiscussionModerate |
		PermBlogView | PermBlogCreate | PermBlogComment | PermBlogModerate |
		PermSubmissionCreate | PermTeamJoin | PermTeamManage,
}

type Team struct {
	ID          uuid.UUID `json:"id"`
	Slug        string    `json:"slug,omitempty"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	IconURL     string    `json:"iconUrl,omitempty"`
	OwnerID     uuid.UUID `json:"ownerId,omitempty"`
	IsPublic    bool      `json:"isPublic"`
	JoinType    JoinType  `json:"joinType"`
	CreatedAt   time.Time `json:"createdAt"`

	// Viewer-computed fields, filled by TeamView on read; explicit false is
	// meaningful for the frontend filters, so they never use omitempty.
	MemberCount int  `json:"memberCount"`
	IsMember    bool `json:"isMember"`
	IsOwner     bool `json:"isOwner"`
}

type Override struct {
	Allow Permission
	Deny  Permission
}

func effectiveSiteOverride(site, global Override) Override {
	mentioned := site.Allow | site.Deny
	return Override{
		Allow: site.Allow | (global.Allow &^ mentioned),
		Deny:  site.Deny | (global.Deny &^ mentioned),
	}
}

type BlacklistEntry struct {
	TeamID    uuid.UUID `json:"teamId"`
	UserID    uuid.UUID `json:"userId"`
	Reason    string    `json:"reason"`
	AddedBy   uuid.UUID `json:"addedBy"`
	CreatedAt time.Time `json:"createdAt"`
}

type JoinRequest struct {
	ID        uuid.UUID  `json:"id"`
	TeamID    uuid.UUID  `json:"teamId"`
	UserID    uuid.UUID  `json:"userId"`
	Status    string     `json:"status"`
	Message   string     `json:"message,omitempty"`
	DecidedBy uuid.UUID  `json:"decidedBy,omitempty"`
	DecidedAt *time.Time `json:"decidedAt,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
}

// Decision explains an authorization outcome so it can be audited or logged.
type Decision struct {
	Allowed bool
	Reason  string
}

func allow(reason string) Decision { return Decision{Allowed: true, Reason: reason} }
func deny(reason string) Decision  { return Decision{Allowed: false, Reason: reason} }

// MaxTeamDescription bounds profile markdown stored for a team or site.
const MaxTeamDescription = 16384

type SiteHomepage struct {
	Description string      `json:"description"`
	Countdowns  []Countdown `json:"countdowns"`
}

type Service struct {
	db         *sql.DB
	mu         sync.RWMutex
	identities IdentitySource

	teams        map[uuid.UUID]*Team
	homepage     SiteHomepage
	teamProfiles map[uuid.UUID][]TeamProfileRevision
	members      map[uuid.UUID]map[uuid.UUID]Role
	blacklists   map[uuid.UUID]map[uuid.UUID]BlacklistEntry
	invites      map[uuid.UUID]map[string]struct{}
	joinRequests map[uuid.UUID]map[uuid.UUID]*JoinRequest

	globalOverrides map[uuid.UUID]Override
	siteOverrides   map[uuid.UUID]Override
	teamOverrides   map[uuid.UUID]map[uuid.UUID]Override

	contests             map[uuid.UUID]*Contest
	bySlug               map[string]uuid.UUID
	participants         map[uuid.UUID]map[uuid.UUID]bool
	contestACLs          map[uuid.UUID][]ContestACLRevision
	pendingContestACL    []ContestACLRevision
	pendingContestConfig []ContestConfigRevision
	pendingTeamProfile   []TeamProfileRevision
	contestInvitees      map[uuid.UUID]map[uuid.UUID]bool
	contestRoleFacts     map[uuid.UUID]map[uuid.UUID]Role
	virtuals             map[uuid.UUID]*VirtualParticipation

	submissions SubmissionSource
}

func NewService(identities IdentitySource) *Service {
	s := &Service{
		identities:       identities,
		teams:            map[uuid.UUID]*Team{},
		members:          map[uuid.UUID]map[uuid.UUID]Role{},
		blacklists:       map[uuid.UUID]map[uuid.UUID]BlacklistEntry{},
		invites:          map[uuid.UUID]map[string]struct{}{},
		joinRequests:     map[uuid.UUID]map[uuid.UUID]*JoinRequest{},
		globalOverrides:  map[uuid.UUID]Override{},
		siteOverrides:    map[uuid.UUID]Override{},
		teamProfiles:     map[uuid.UUID][]TeamProfileRevision{},
		teamOverrides:    map[uuid.UUID]map[uuid.UUID]Override{},
		contests:         map[uuid.UUID]*Contest{},
		bySlug:           map[string]uuid.UUID{},
		participants:     map[uuid.UUID]map[uuid.UUID]bool{},
		contestACLs:      map[uuid.UUID][]ContestACLRevision{},
		contestInvitees:  map[uuid.UUID]map[uuid.UUID]bool{},
		contestRoleFacts: map[uuid.UUID]map[uuid.UUID]Role{},
		virtuals:         map[uuid.UUID]*VirtualParticipation{},
	}
	return s
}

// SetSubmissionSource wires the judge submission feed used to derive
// scoreboards; the api composition root calls this after constructing both
// services to avoid a construction cycle.
func (s *Service) SetSubmissionSource(source SubmissionSource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.submissions = source
}

// ---------------------------------------------------------------------------
// Team registry and membership

type TeamInput struct {
	Name        string
	Slug        string
	Description string
	IsPublic    bool
	JoinType    JoinType
}

func (s *Service) CreateTeam(actor uuid.UUID, input TeamInput) (Team, error) {
	if s.db != nil {
		var dbResult0 Team
		var dbResult1 error
		databaseError := s.runDatabase("", actor, true, "CreateTeam", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.CreateTeam(actor, input)
			if dbResult1 == nil {
				rows.pendingTeamProfile = append(rows.pendingTeamProfile, TeamProfileRevision{ID: uuid.New(), TeamID: dbResult0.ID, Profile: teamProfileContent(dbResult0), ChangedBy: actor, Reason: "team created", CreatedAt: time.Now().UTC()})
			}
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	input.Name = strings.TrimSpace(input.Name)
	if actor == uuid.Nil || input.Name == "" || len(input.Name) > 128 ||
		(input.JoinType != JoinOpen && input.JoinType != JoinInvite && input.JoinType != JoinClosed) {
		return Team{}, ErrInvalidInput
	}
	if !s.identities.IsActiveUser(actor) {
		return Team{}, ErrForbidden
	}
	if len(strings.TrimSpace(input.Description)) > MaxTeamDescription {
		return Team{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	slug := strings.ToLower(strings.TrimSpace(input.Slug))
	if slug != "" {
		if !validTeamSlug(slug) {
			return Team{}, ErrInvalidInput
		}
		for _, existing := range s.teams {
			if existing.Slug == slug {
				return Team{}, ErrInvalidInput
			}
		}
	}
	now := time.Now().UTC()
	created := &Team{
		ID: uuid.New(), Slug: slug, Name: input.Name,
		Description: strings.TrimSpace(input.Description), OwnerID: actor,
		IsPublic: input.IsPublic, JoinType: input.JoinType, CreatedAt: now,
	}
	s.teams[created.ID] = created
	s.members[created.ID] = map[uuid.UUID]Role{actor: RoleOwner}
	s.teamProfiles[created.ID] = []TeamProfileRevision{{ID: uuid.New(), TeamID: created.ID, Revision: 1, Profile: teamProfileContent(*created), ChangedBy: actor, Reason: "team created", CreatedAt: now}}
	return *created, nil
}

func validTeamSlug(slug string) bool {
	if len(slug) < 2 || len(slug) > 128 {
		return false
	}
	for _, r := range slug {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func (s *Service) Team(id uuid.UUID) (Team, bool) {
	if s.db != nil {
		var dbResult0 Team
		var dbResult1 bool
		databaseError := s.runDatabase(id.String(), uuid.Nil, false, "Team", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.Team(id)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0, dbResult1
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.teams[id]
	if !ok {
		return Team{}, false
	}
	return *d, true
}

func (s *Service) PublicTeams() []Team {
	if s.db != nil {
		var dbResult0 []Team
		databaseError := s.runDatabase("", uuid.Nil, false, "PublicTeams", "", func(rows *Service) error {
			dbResult0 = rows.PublicTeams()
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Team, 0)
	for _, d := range s.teams {
		if d.IsPublic {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// TeamsForUser returns every team domain the user belongs to, oldest first.
func (s *Service) TeamsForUser(userID uuid.UUID) []Team {
	if s.db != nil {
		var dbResult0 []Team
		databaseError := s.runDatabase("", uuid.Nil, false, "TeamsForUser", "", func(rows *Service) error {
			dbResult0 = rows.TeamsForUser(userID)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Team, 0)
	for domainID, members := range s.members {
		if _, member := members[userID]; !member {
			continue
		}
		if d, ok := s.teams[domainID]; ok {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// TeamUpdate mutates a team profile.  Profile fields (name, description,
// iconUrl, isPublic) require owner/super_admin; the join policy additionally
// admits admins and above.
type TeamUpdate struct {
	Name        *string
	Description *string
	IconURL     *string
	IsPublic    *bool
	JoinType    *JoinType
}

func (s *Service) UpdateTeam(actor, teamID uuid.UUID, update TeamUpdate) (Team, error) {
	if s.db != nil {
		var dbResult0 Team
		var dbResult1 error
		databaseError := s.runDatabase(teamID.String(), actor, true, "UpdateTeam", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.UpdateTeam(actor, teamID, update)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.teams[teamID]
	if !ok {
		return Team{}, ErrNotFound
	}
	role, isMember := s.members[teamID][actor]
	platformAdmin := s.identities.IsAdmin(actor)
	if !platformAdmin {
		rank := RoleRank(role)
		profileAllowed := isMember && (rank >= RoleRank(RoleSuperAdmin) || actor == d.OwnerID)
		policyAllowed := isMember && rank >= RoleRank(RoleAdmin)
		if !profileAllowed && !policyAllowed {
			return Team{}, ErrForbidden
		}
		if !profileAllowed && (update.Name != nil || update.Description != nil ||
			update.IconURL != nil || update.IsPublic != nil) {
			return Team{}, ErrForbidden
		}
		if !policyAllowed && update.JoinType != nil {
			return Team{}, ErrForbidden
		}
	}
	if update.Name != nil {
		name := strings.TrimSpace(*update.Name)
		if name == "" || len(name) > 128 {
			return Team{}, ErrInvalidInput
		}
		d.Name = name
	}
	if update.Description != nil {
		description := strings.TrimSpace(*update.Description)
		if len(description) > MaxTeamDescription {
			return Team{}, ErrInvalidInput
		}
		d.Description = description
	}
	if update.IconURL != nil {
		icon := strings.TrimSpace(*update.IconURL)
		if !validIconURL(icon) {
			return Team{}, ErrInvalidInput
		}
		d.IconURL = icon
	}
	if update.IsPublic != nil {
		d.IsPublic = *update.IsPublic
	}
	if update.JoinType != nil {
		if *update.JoinType != JoinOpen && *update.JoinType != JoinInvite && *update.JoinType != JoinClosed {
			return Team{}, ErrInvalidInput
		}
		d.JoinType = *update.JoinType
	}
	return s.teamViewLocked(*d, actor), nil
}

// validIconURL accepts empty values, HTTP(S) URLs, or exact raw asset references.
func validIconURL(raw string) bool {
	return assetref.IsURLOrImageReference(raw)
}

// TeamView returns the team profile with viewer-computed fields filled.
func (s *Service) TeamView(team Team, actor uuid.UUID) Team {
	if s.db != nil {
		var dbResult0 Team
		databaseError := s.runDatabase("", actor, false, "TeamView", "", func(rows *Service) error {
			dbResult0 = rows.TeamView(team, actor)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.teamViewLocked(team, actor)
}

// teamViewLocked expects s.mu to be held.
func (s *Service) teamViewLocked(team Team, actor uuid.UUID) Team {
	team.MemberCount = len(s.members[team.ID])
	role, isMember := s.members[team.ID][actor]
	team.IsMember = isMember
	team.IsOwner = isMember && role == RoleOwner
	return team
}

// RemoveMember removes a member strictly below the actor's rank.  The owner
// can only leave via ownership transfer, never be removed.  alsoBlacklist
// simultaneously writes the permanent join blacklist and clears pending
// join requests.
func (s *Service) RemoveMember(actor, teamID, userID uuid.UUID, reason string, alsoBlacklist bool) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(teamID.String(), actor, true, "RemoveMember", reason, func(rows *Service) error {
			dbResult0 = rows.RemoveMember(actor, teamID, userID, reason, alsoBlacklist)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.teams[teamID]
	if !ok {
		return ErrNotFound
	}
	actorRole, actorIsMember := s.members[teamID][actor]
	if !s.identities.IsAdmin(actor) {
		if !actorIsMember || RoleRank(actorRole) < RoleRank(RoleAdmin) {
			return ErrForbidden
		}
		targetRole, isMember := s.members[teamID][userID]
		if !isMember {
			return ErrInvalidInput
		}
		if targetRole == RoleOwner {
			return ErrOwnerTransferOnly
		}
		if RoleRank(actorRole) <= RoleRank(targetRole) {
			return ErrRankInsufficient
		}
	}
	delete(s.members[teamID], userID)
	delete(s.joinRequests[teamID], userID)
	if alsoBlacklist {
		if s.blacklists[teamID] == nil {
			s.blacklists[teamID] = map[uuid.UUID]BlacklistEntry{}
		}
		s.blacklists[teamID][userID] = BlacklistEntry{
			TeamID: teamID, UserID: userID, Reason: strings.TrimSpace(reason),
			AddedBy: actor, CreatedAt: time.Now().UTC(),
		}
	}
	return nil
}

// Blacklists lists the team blacklist (admins and above).
func (s *Service) Blacklists(actor, teamID uuid.UUID) ([]BlacklistEntry, error) {
	if s.db != nil {
		var dbResult0 []BlacklistEntry
		var dbResult1 error
		databaseError := s.runDatabase(teamID.String(), actor, false, "Blacklists", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.Blacklists(actor, teamID)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.teams[teamID]
	if !ok {
		return nil, ErrNotFound
	}
	if !s.identities.IsAdmin(actor) {
		role, isMember := s.members[teamID][actor]
		if !isMember || RoleRank(role) < RoleRank(RoleAdmin) {
			return nil, ErrForbidden
		}
	}
	out := make([]BlacklistEntry, 0, len(s.blacklists[teamID]))
	for _, entry := range s.blacklists[teamID] {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// Unblacklist removes a user from the permanent join blacklist; the user may
// join again afterwards.
func (s *Service) Unblacklist(actor, teamID, userID uuid.UUID, reason string) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(teamID.String(), actor, true, "Unblacklist", reason, func(rows *Service) error {
			dbResult0 = rows.Unblacklist(actor, teamID, userID, reason)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.teams[teamID]
	if !ok {
		return ErrNotFound
	}
	role, isMember := s.members[teamID][actor]
	if !s.identities.IsAdmin(actor) {
		if !isMember || RoleRank(role) < RoleRank(RoleAdmin) {
			return ErrForbidden
		}
	}
	if _, banned := s.blacklists[teamID][userID]; !banned {
		return ErrNotFound
	}
	delete(s.blacklists[teamID], userID)
	return nil
}

// ListTeams returns every public team and the caller's private teams (including unlisted
// membership).
func (s *Service) ListTeams(actor uuid.UUID) []Team {
	if s.db != nil {
		var dbResult0 []Team
		databaseError := s.runDatabase("", actor, false, "ListTeams", "", func(rows *Service) error {
			dbResult0 = rows.ListTeams(actor)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := map[uuid.UUID]struct{}{}
	out := []Team{}
	for _, d := range s.teams {
		if _, member := s.members[d.ID][actor]; !d.IsPublic && !member && !s.identities.IsAdmin(actor) {
			continue
		}
		if _, duplicate := seen[d.ID]; duplicate {
			continue
		}
		seen[d.ID] = struct{}{}
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// IsPlatformAdmin exposes the site-administrator check used by the expose
// endpoints (problems/posts/contests global promotion).
func (s *Service) IsPlatformAdmin(actor uuid.UUID) bool { return s.identities.IsAdmin(actor) }

func (s *Service) SiteHomepage() (SiteHomepage, error) {
	if s.db != nil {
		var raw []byte
		err := s.db.QueryRow(`SELECT data FROM site.homepage WHERE singleton`).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return SiteHomepage{Countdowns: []Countdown{}}, nil
		}
		if err != nil {
			return SiteHomepage{}, err
		}
		var out SiteHomepage
		if err := json.Unmarshal(raw, &out); err != nil {
			return out, err
		}
		if out.Countdowns == nil {
			out.Countdowns = []Countdown{}
		}
		return out, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.homepage
	out.Countdowns = append([]Countdown{}, out.Countdowns...)
	return out, nil
}

func (s *Service) UpdateSiteHomepage(actor uuid.UUID, input SiteHomepage, reason string) (SiteHomepage, error) {
	if strings.TrimSpace(reason) == "" || len(reason) > 2048 || len(input.Description) > MaxTeamDescription {
		return SiteHomepage{}, ErrInvalidInput
	}
	countdowns, err := normalizeCountdowns(input.Countdowns)
	if err != nil {
		return SiteHomepage{}, err
	}
	input.Countdowns = countdowns
	if s.db != nil {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{})
		if err != nil {
			return SiteHomepage{}, err
		}
		defer tx.Rollback()
		var allowed bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM auth.users WHERE id=$1 AND is_active AND role='admin')`, actor).Scan(&allowed); err != nil {
			return SiteHomepage{}, err
		}
		if !allowed {
			return SiteHomepage{}, ErrForbidden
		}
		raw, err := json.Marshal(input)
		if err != nil {
			return SiteHomepage{}, err
		}
		if _, err := tx.Exec(`INSERT INTO site.homepage(singleton,data) VALUES(true,$1) ON CONFLICT(singleton) DO UPDATE SET data=EXCLUDED.data,updated_at=now()`, raw); err != nil {
			return SiteHomepage{}, err
		}
		if err := tx.Commit(); err != nil {
			return SiteHomepage{}, err
		}
		return input, nil
	}
	if !s.identities.IsActiveUser(actor) || !s.identities.IsAdmin(actor) {
		return SiteHomepage{}, ErrForbidden
	}
	s.mu.Lock()
	s.homepage = input
	s.mu.Unlock()
	return input, nil
}

// TeamProfile returns a team's profile with viewer-computed fields.
func (s *Service) TeamProfile(actor, teamID uuid.UUID) (Team, error) {
	if s.db != nil {
		var dbResult0 Team
		var dbResult1 error
		databaseError := s.runDatabase(teamID.String(), actor, false, "TeamProfile", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.TeamProfile(actor, teamID)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.teams[teamID]
	if !ok {
		return Team{}, ErrNotFound
	}
	if !d.IsPublic {
		if _, member := s.members[d.ID][actor]; !member && !s.identities.IsAdmin(actor) {
			return Team{}, ErrForbidden
		}
	}
	return s.teamViewLocked(*d, actor), nil
}

func (s *Service) RoleIn(domainID, userID uuid.UUID) (Role, bool) {
	if s.db != nil {
		var dbResult0 Role
		var dbResult1 bool
		databaseError := s.runDatabase(domainID.String(), uuid.Nil, false, "RoleIn", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.RoleIn(domainID, userID)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0, dbResult1
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	role, ok := s.members[domainID][userID]
	return role, ok
}

func (s *Service) IsMember(domainID, userID uuid.UUID) bool {
	if s.db != nil {
		var dbResult0 bool
		databaseError := s.runDatabase(domainID.String(), uuid.Nil, false, "IsMember", "", func(rows *Service) error {
			dbResult0 = rows.IsMember(domainID, userID)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	_, ok := s.RoleIn(domainID, userID)
	return ok
}

func (s *Service) Members(domainID uuid.UUID) map[uuid.UUID]Role {
	if s.db != nil {
		var dbResult0 map[uuid.UUID]Role
		databaseError := s.runDatabase(domainID.String(), uuid.Nil, false, "Members", "", func(rows *Service) error {
			dbResult0 = rows.Members(domainID)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[uuid.UUID]Role, len(s.members[domainID]))
	for userID, role := range s.members[domainID] {
		out[userID] = role
	}
	return out
}

// ---------------------------------------------------------------------------
// Join flow

type JoinOutcome struct {
	Team   Team   `json:"team"`
	Status string `json:"status"` // joined | pending
}

// JoinByUUID implements the team join contract: blacklist first (permanent,
// regardless of later join-type changes), then join_type handling.
func (s *Service) JoinByUUID(actor, teamID uuid.UUID, inviteToken, message string) (JoinOutcome, error) {
	if s.db != nil {
		var dbResult0 JoinOutcome
		var dbResult1 error
		databaseError := s.runDatabase(teamID.String(), actor, true, "JoinByUUID", "", func(rows *Service) error {
			dbResult0, dbResult1 = rows.JoinByUUID(actor, teamID, inviteToken, message)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if actor == uuid.Nil || teamID == uuid.Nil {
		return JoinOutcome{}, ErrInvalidInput
	}
	if !s.identities.IsActiveUser(actor) {
		return JoinOutcome{}, ErrForbidden
	}
	message = strings.TrimSpace(message)
	if len(message) > 2048 {
		return JoinOutcome{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.teams[teamID]
	if !ok {
		return JoinOutcome{}, ErrNotFound
	}
	if _, banned := s.blacklists[teamID][actor]; banned {
		return JoinOutcome{}, ErrBlacklisted
	}
	if _, already := s.members[teamID][actor]; already {
		return JoinOutcome{Team: *d, Status: "joined"}, nil
	}
	switch d.JoinType {
	case JoinOpen:
		s.addMemberLocked(teamID, actor, RoleMember)
		return JoinOutcome{Team: *d, Status: "joined"}, nil
	case JoinInvite:
		if inviteToken = strings.TrimSpace(inviteToken); inviteToken != "" {
			if _, valid := s.invites[teamID][inviteToken]; valid {
				s.addMemberLocked(teamID, actor, RoleMember)
				return JoinOutcome{Team: *d, Status: "joined"}, nil
			}
			return JoinOutcome{}, ErrForbidden
		}
		if request, exists := s.joinRequests[teamID][actor]; exists && request.Status == "pending" {
			return JoinOutcome{Team: *d, Status: "pending"}, nil
		}
		if s.joinRequests[teamID] == nil {
			s.joinRequests[teamID] = map[uuid.UUID]*JoinRequest{}
		}
		s.joinRequests[teamID][actor] = &JoinRequest{
			ID: uuid.New(), TeamID: teamID, UserID: actor, Status: "pending",
			Message: message, CreatedAt: time.Now().UTC(),
		}
		return JoinOutcome{Team: *d, Status: "pending"}, nil
	default: // closed
		return JoinOutcome{}, ErrJoinClosed
	}
}

func (s *Service) addMemberLocked(domainID, userID uuid.UUID, role Role) {
	if s.members[domainID] == nil {
		s.members[domainID] = map[uuid.UUID]Role{}
	}
	s.members[domainID][userID] = role
}

// AddInviteToken registers a one-shot join token for invite-only teams
// (administrative/testing seam; production issues tokens per invitation row).
func (s *Service) AddInviteToken(domainID uuid.UUID, token string) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(domainID.String(), uuid.Nil, true, "AddInviteToken", "", func(rows *Service) error {
			dbResult0 = rows.AddInviteToken(domainID, token)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	token = strings.TrimSpace(token)
	if token == "" {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.teams[domainID]; !ok {
		return ErrNotFound
	}
	if s.invites[domainID] == nil {
		s.invites[domainID] = map[string]struct{}{}
	}
	s.invites[domainID][token] = struct{}{}
	return nil
}

func (s *Service) Blacklist(domainID, actor, userID uuid.UUID, reason string) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(domainID.String(), actor, true, "Blacklist", reason, func(rows *Service) error {
			dbResult0 = rows.Blacklist(domainID, actor, userID, reason)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.teams[domainID]; !ok {
		return ErrNotFound
	}
	if role, ok := s.members[domainID][actor]; !ok || RoleRank(role) < RoleRank(RoleAdmin) {
		if !s.identities.IsAdmin(actor) {
			return ErrForbidden
		}
	}
	if s.identities.IsAdmin(userID) {
		return ErrRankInsufficient
	}
	if s.blacklists[domainID] == nil {
		s.blacklists[domainID] = map[uuid.UUID]BlacklistEntry{}
	}
	s.blacklists[domainID][userID] = BlacklistEntry{
		TeamID: domainID, UserID: userID, Reason: strings.TrimSpace(reason),
		AddedBy: actor, CreatedAt: time.Now().UTC(),
	}
	delete(s.members[domainID], userID)
	delete(s.joinRequests[domainID], userID)
	return nil
}

// SetJoinType lets tests and administrators flip join policy; blacklisted
// users remain excluded, which the join flow re-verifies on every attempt.
func (s *Service) SetJoinType(domainID uuid.UUID, joinType JoinType) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(domainID.String(), uuid.Nil, true, "SetJoinType", "", func(rows *Service) error {
			dbResult0 = rows.SetJoinType(domainID, joinType)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	if joinType != JoinOpen && joinType != JoinInvite && joinType != JoinClosed {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.teams[domainID]
	if !ok {
		return ErrNotFound
	}
	d.JoinType = joinType
	return nil
}

// ---------------------------------------------------------------------------
// Permission evaluator

// Authorize evaluates one permission for actor inside domainID.  Precedence
// (first layer that decides wins; deny beats allow inside a layer):
// hard gates -> domain override -> global override
// -> domain role -> global baseline -> fail closed.
func (s *Service) Authorize(actor, domainID uuid.UUID, permission Permission) Decision {
	if domainID != uuid.Nil && (permission == PermProblemManageAll || permission == PermContestManageAll) {
		return deny("site_resource_manager_only")
	}
	if s.db != nil {
		var dbResult0 Decision
		databaseError := s.runDatabase(databaseScope(domainID), actor, false, "Authorize", "", func(rows *Service) error {
			dbResult0 = rows.Authorize(actor, domainID, permission)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
		return deny("account_inactive")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if domainID == uuid.Nil {
		override := effectiveSiteOverride(s.siteOverrides[actor], s.globalOverrides[actor])
		if override.Deny&permission != 0 {
			return deny("global_deny_override")
		}
		if override.Allow&permission != 0 {
			return allow("global_allow_override")
		}
		if s.identities.IsAdmin(actor) {
			return allow("global_role:admin")
		}
		return deny("no_matching_rule")
	}
	if _, exists := s.teams[domainID]; !exists {
		return deny("team_not_found")
	}
	if _, banned := s.blacklists[domainID][actor]; banned { // hard gate
		return deny("team_blacklisted")
	}
	if override, ok := s.teamOverrides[domainID][actor]; ok { // domain override
		if override.Deny&permission != 0 {
			return deny("team_deny_override")
		}
		if override.Allow&permission != 0 {
			return allow("team_allow_override")
		}
	}
	return resolveDefaultFacts(s.globalOverrides[actor], s.members[domainID][actor], s.hasMember(domainID, actor), func() bool { return s.identities.IsAdmin(actor) }, permission)
}

func (s *Service) hasMember(domainID, actor uuid.UUID) bool {
	_, ok := s.members[domainID][actor]
	return ok
}

func resolveDefaultFacts(global Override, role Role, member bool, isAdmin func() bool, permission Permission) Decision {
	if global.Deny&permission != 0 {
		return deny("global_deny_override")
	}
	if global.Allow&permission != 0 {
		return allow("global_allow_override")
	}
	if member {
		if roleBaselines[role]&permission != 0 {
			return allow("team_role:" + string(role))
		}
		return deny("team_role_missing")
	}
	if isAdmin() {
		return allow("global_role:admin")
	}
	return deny("no_matching_rule")
}

func (s *Service) Authorized(actor, domainID uuid.UUID, permission Permission) bool {
	if s.db != nil {
		var dbResult0 bool
		databaseError := s.runDatabase(databaseScope(domainID), actor, false, "Authorized", "", func(rows *Service) error {
			dbResult0 = rows.Authorized(actor, domainID, permission)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	return s.Authorize(actor, domainID, permission).Allowed
}

// AllowedByDefault evaluates a personal-scope action (publishing a personal
// blog, commenting on a public resource).  Unlike Authorized it fails open
// only at the final layer: hard gates (inactive account, blacklist) and any
// explicit deny override still block, and domain members still need the role
// bit — but an ordinary active user with no matching rule is allowed.  This
// is what separates the personal tier from the domain tier: team-domain
// actions require membership (Authorized), global-domain personal actions
// default-allow (AllowedByDefault).
func (s *Service) AllowedByDefault(actor, domainID uuid.UUID, permission Permission) bool {
	if s.db != nil {
		var dbResult0 bool
		databaseError := s.runDatabase(databaseScope(domainID), actor, false, "AllowedByDefault", "", func(rows *Service) error {
			dbResult0 = rows.AllowedByDefault(actor, domainID, permission)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
		return false
	}
	decision := s.Authorize(actor, domainID, permission)
	if decision.Allowed {
		return true
	}
	return decision.Reason == "no_matching_rule"
}

// MayViewTeamSubmissions authorizes scope=team listings: team members,
// team admins and above, and platform admins.
func (s *Service) MayViewTeamSubmissions(teamID, actor uuid.UUID) bool {
	if s.db != nil {
		var dbResult0 bool
		databaseError := s.runDatabase(teamID.String(), actor, false, "MayViewTeamSubmissions", "", func(rows *Service) error {
			dbResult0 = rows.MayViewTeamSubmissions(teamID, actor)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	if s.identities.IsAdmin(actor) {
		return true
	}
	return s.IsMember(teamID, actor) || s.IsTeamAdmin(teamID, actor)
}

// IsTeamAdmin reports whether actor holds at least the admin rank inside
// the domain (platform admins outrank every team hierarchy).
func (s *Service) IsTeamAdmin(domainID, actor uuid.UUID) bool {
	if s.db != nil {
		var dbResult0 bool
		databaseError := s.runDatabase(domainID.String(), actor, false, "IsTeamAdmin", "", func(rows *Service) error {
			dbResult0 = rows.IsTeamAdmin(domainID, actor)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	if s.identities.IsAdmin(actor) {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.isDomainAdminLocked(domainID, actor)
}

// isDomainAdminLocked expects s.mu to be held (read or write).
func (s *Service) isDomainAdminLocked(domainID, actor uuid.UUID) bool {
	if s.identities.IsAdmin(actor) {
		return true
	}
	role, ok := s.members[domainID][actor]
	return ok && RoleRank(role) >= RoleRank(RoleAdmin)
}

// ---------------------------------------------------------------------------
// Per-user overrides (batch administrative API)

type BatchPermissionUpdate struct {
	UserID uuid.UUID
	Allow  []string
	Deny   []string
	Clear  []string
}

type OverrideView struct {
	UserID           uuid.UUID `json:"userId"`
	AllowPermissions []string  `json:"allowPermissions"`
	DenyPermissions  []string  `json:"denyPermissions"`
}

const maxBatchPermissionEntries = 100

// RankError reports the users an administrative actor may not manage; the
// API surfaces them as error details so the admin UI can highlight rows.
type RankError struct {
	Offenders []uuid.UUID
}

func (e *RankError) Error() string {

	return "actor rank is insufficient for one or more targets"
}

// BatchUpdatePermissions validates every entry (rank checks + mask disjoint
// constraints) before applying anything: one hierarchy violation rejects the
// whole request, mirroring the transactional contract in
// docs/domain-authorization.md.
func (s *Service) BatchUpdatePermissions(actor, domainID uuid.UUID, scope string, updates []BatchPermissionUpdate, reason string) ([]OverrideView, error) {
	if s.db != nil {
		var dbResult0 []OverrideView
		var dbResult1 error
		databaseError := s.runDatabase(databaseScope(domainID), actor, true, "BatchUpdatePermissions", reason, func(rows *Service) error {
			dbResult0, dbResult1 = rows.BatchUpdatePermissions(actor, domainID, scope, updates, reason)
			return dbResult1
		})
		if databaseError != nil {
			return dbResult0, databaseError
		}
		return dbResult0, dbResult1
	}

	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return nil, ErrInvalidInput
	}
	if len(updates) == 0 || len(updates) > maxBatchPermissionEntries {
		return nil, ErrInvalidInput
	}
	global := scope == "site"
	teamScope := scope == "team"
	if !global && !teamScope {
		return nil, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	platformAdmin := s.identities.IsAdmin(actor)
	var actorRole Role
	actorIsMember := false
	if teamScope {
		if _, ok := s.teams[domainID]; !ok {
			return nil, ErrNotFound
		}
		actorRole, actorIsMember = s.members[domainID][actor]
	}
	if global {
		if !platformAdmin {
			return nil, ErrForbidden
		}
	} else if !platformAdmin {
		if !actorIsMember || RoleRank(actorRole) < RoleRank(RoleAdmin) {
			return nil, ErrForbidden
		}
	}
	type applied struct {
		userID  uuid.UUID
		next    Override
		changed Permission
	}
	pending := make([]applied, 0, len(updates))
	seen := make(map[uuid.UUID]struct{}, len(updates))
	var offenders []uuid.UUID
	for _, update := range updates {
		if _, duplicate := seen[update.UserID]; duplicate || update.UserID == uuid.Nil || !s.identities.IsActiveUser(update.UserID) {
			return nil, ErrInvalidInput
		}
		seen[update.UserID] = struct{}{}
		allowBits, denyBits, clearBits, err := parseMaskLists(update)
		if err != nil {
			return nil, err
		}
		if teamScope && (allowBits|denyBits|clearBits)&(adminPermissionMask|siteResourceManagerPermissionMask) != 0 {
			return nil, ErrInvalidInput
		}
		if global && (allowBits|denyBits|clearBits)&(adminPermissionMask|siteResourceManagerPermissionMask) != 0 {
			// Site-only capabilities and resource manager grants target active moderators.
			// They cannot be smuggled through a mixed batch.
			role, ok := s.identities.(interface{ Role(uuid.UUID) string })
			if !s.identities.IsActiveUser(update.UserID) || !ok || role.Role(update.UserID) != "moderator" {
				return nil, ErrInvalidInput
			}
		}
		// Rank protection: an actor may only manage strictly lower-ranked
		// members.  Admin cannot touch SuperAdmin/Owner or peers; SuperAdmin
		// cannot touch Owner.  Global overrides on platform admins are
		// reserved for platform admins.  Violations are collected so the API
		// can report every offender, then reject the whole batch.
		if !platformAdmin && teamScope {
			if targetRole, isMember := s.members[domainID][update.UserID]; isMember && RoleRank(actorRole) <= RoleRank(targetRole) {
				offenders = append(offenders, update.UserID)
				continue
			}
			if global && s.identities.IsAdmin(update.UserID) {
				offenders = append(offenders, update.UserID)
				continue
			}
		}
		var current Override
		if global {
			current = effectiveSiteOverride(s.siteOverrides[update.UserID], s.globalOverrides[update.UserID])
		} else if teamOverrides, ok := s.teamOverrides[domainID]; ok {
			current = teamOverrides[update.UserID]
		}
		next := Override{
			Allow: (current.Allow | allowBits) &^ denyBits &^ clearBits,
			Deny:  (current.Deny | denyBits) &^ allowBits &^ clearBits,
		}
		pending = append(pending, applied{userID: update.UserID, next: next, changed: allowBits | denyBits | clearBits})
	}
	if len(offenders) > 0 {
		return nil, &RankError{Offenders: offenders}
	}
	views := make([]OverrideView, 0, len(pending))
	for _, item := range pending {
		if global {
			s.globalOverrides[item.userID] = item.next
			site := s.siteOverrides[item.userID]
			site.Allow &^= item.changed
			site.Deny &^= item.changed
			s.siteOverrides[item.userID] = site
		} else if teamScope {
			if s.teamOverrides[domainID] == nil {
				s.teamOverrides[domainID] = map[uuid.UUID]Override{}
			}
			s.teamOverrides[domainID][item.userID] = item.next
		}
		views = append(views, OverrideView{
			UserID:           item.userID,
			AllowPermissions: codesForMask(item.next.Allow),
			DenyPermissions:  codesForMask(item.next.Deny),
		})
	}
	return views, nil
}

func parseMaskLists(update BatchPermissionUpdate) (allow, deny, clear Permission, err error) {
	for _, list := range []struct {
		codes []string
		bits  *Permission
	}{{update.Allow, &allow}, {update.Deny, &deny}, {update.Clear, &clear}} {
		for _, code := range list.codes {
			bit, ok := ParsePermission(code)
			if !ok {
				return 0, 0, 0, ErrInvalidInput
			}
			if *list.bits&bit != 0 {
				return 0, 0, 0, ErrInvalidInput
			}
			*list.bits |= bit
		}
	}
	if allow&deny != 0 || allow&clear != 0 || deny&clear != 0 {
		return 0, 0, 0, ErrConflictingMasks
	}
	return allow, deny, clear, nil
}

func codesForMask(mask Permission) []string {
	codes := make([]string, 0)
	// Stable order by bit position.
	for bit := 0; bit < 64; bit++ {
		permission := Permission(1) << uint(bit)
		if mask&permission == 0 {
			continue
		}
		for code, candidate := range permissionCodes {
			if candidate == permission {
				codes = append(codes, code)
				break
			}
		}
	}
	return codes
}

// OverridesFor returns the effective override view for one user.
func (s *Service) OverridesFor(domainID, userID uuid.UUID, global bool) OverrideView {
	if s.db != nil {
		var dbResult0 OverrideView
		databaseError := s.runDatabase(databaseScope(domainID), uuid.Nil, false, "OverridesFor", "", func(rows *Service) error {
			dbResult0 = rows.OverridesFor(domainID, userID, global)
			return nil
		})
		if databaseError != nil {
			panic(databaseError)
		}
		return dbResult0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	var current Override
	if global {
		current = s.globalOverrides[userID]
	} else {
		current = s.teamOverrides[domainID][userID]
	}
	return OverrideView{
		UserID:           userID,
		AllowPermissions: codesForMask(current.Allow),
		DenyPermissions:  codesForMask(current.Deny),
	}
}

// SiteOverridesFor returns the effective site override after applying
// migrated site-only values over the global fallback.
func (s *Service) SiteOverridesFor(userID uuid.UUID) OverrideView {
	if s.db != nil {
		var result OverrideView
		if err := s.runDatabase(siteDatabaseScope, uuid.Nil, false, "SiteOverridesFor", "", func(rows *Service) error {
			result = rows.SiteOverridesFor(userID)
			return nil
		}); err != nil {
			panic(err)
		}
		return result
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	current := effectiveSiteOverride(s.siteOverrides[userID], s.globalOverrides[userID])
	return OverrideView{UserID: userID, AllowPermissions: codesForMask(current.Allow), DenyPermissions: codesForMask(current.Deny)}
}

// ---------------------------------------------------------------------------
// Membership administration with anti-escalation rank rules

// ChangeMemberRole enforces the hierarchy contract: actors manage strictly
// lower ranks only, promotion to Admin or above requires SuperAdmin/Owner,
// and the owner role moves only through TransferOwner.
func (s *Service) ChangeMemberRole(actor, domainID, userID uuid.UUID, newRole Role) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(domainID.String(), actor, true, "ChangeMemberRole", "", func(rows *Service) error {
			dbResult0 = rows.ChangeMemberRole(actor, domainID, userID, newRole)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	if newRole != RoleMember && newRole != RoleAdmin && newRole != RoleSuperAdmin && newRole != RoleOwner {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.teams[domainID]; !ok {
		return ErrNotFound
	}
	if newRole == RoleOwner {
		return ErrOwnerTransferOnly
	}
	actorRole, ok := s.members[domainID][actor]
	if !ok && !s.identities.IsAdmin(actor) {
		return ErrForbidden
	}
	platformAdmin := s.identities.IsAdmin(actor)
	if !platformAdmin {
		if !s.identities.IsActiveUser(userID) {
			return ErrInvalidInput
		}
		// Inviting a non-member is allowed for admins and above; existing
		// members still get the strict rank comparison.
		targetRole, isMember := s.members[domainID][userID]
		if !isMember {
			targetRole = RoleMember
		}
		if !isMember && RoleRank(actorRole) < RoleRank(RoleAdmin) {
			return ErrForbidden
		}
		if isMember && RoleRank(actorRole) <= RoleRank(targetRole) {
			return ErrRankInsufficient
		}
		if RoleRank(newRole) >= RoleRank(RoleAdmin) && RoleRank(actorRole) < RoleRank(RoleSuperAdmin) {
			return ErrPromotionRequiresSuperAdmin
		}
	}
	s.addMemberLocked(domainID, userID, newRole)
	return nil
}

// TransferOwner moves ownership and demotes the previous owner to super
// admin.  The root-domain owner is database-managed and never transferable
// through the API.
func (s *Service) TransferOwner(actor, domainID, newOwner uuid.UUID) error {
	if s.db != nil {
		var dbResult0 error
		databaseError := s.runDatabase(domainID.String(), actor, true, "TransferOwner", "", func(rows *Service) error {
			dbResult0 = rows.TransferOwner(actor, domainID, newOwner)
			return dbResult0
		})
		if databaseError != nil {
			return databaseError
		}
		return dbResult0
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.teams[domainID]
	if !ok {
		return ErrNotFound
	}
	actorRole, ok := s.members[domainID][actor]
	if !ok || actorRole != RoleOwner {
		return ErrForbidden
	}
	if _, isMember := s.members[domainID][newOwner]; !isMember {
		return ErrInvalidInput
	}
	d.OwnerID = newOwner
	s.addMemberLocked(domainID, actor, RoleSuperAdmin)
	s.addMemberLocked(domainID, newOwner, RoleOwner)
	return nil
}

// OverridesForUsers reads the current explicit overrides in one database unit.
// Management lists use this instead of issuing one database query per row.
func (s *Service) OverridesForUsers(domainID uuid.UUID, users []uuid.UUID) map[uuid.UUID]OverrideView {
	if s.db != nil {
		var result map[uuid.UUID]OverrideView
		err := s.runDatabase(domainID.String(), uuid.Nil, false, "OverridesForUsers", "", func(rows *Service) error { result = rows.OverridesForUsers(domainID, users); return nil })
		if err != nil {
			panic(err)
		}
		return result
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make(map[uuid.UUID]OverrideView, len(users))
	for _, id := range users {
		value := s.teamOverrides[domainID][id]
		if domainID == uuid.Nil {
			value = effectiveSiteOverride(s.siteOverrides[id], s.globalOverrides[id])
		}
		result[id] = OverrideView{UserID: id, AllowPermissions: codesForMask(value.Allow), DenyPermissions: codesForMask(value.Deny)}
	}
	return result
}
