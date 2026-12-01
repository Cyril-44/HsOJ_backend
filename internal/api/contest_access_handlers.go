package api

import (
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	teamModel "hsoj/internal/team"
	"net/http"
	"strconv"
)

func contestPathID(r *http.Request) (uuid.UUID, error) {
	return uuid.Parse(chi.URLParam(r, "contestId"))
}
func (s *Server) contestACL(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := contestPathID(r)
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest", nil)
		return
	}
	value, err := s.teamService.ContestACL(u.ID, id)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, value)
}
func (s *Server) contestACLChange(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := contestPathID(r)
	var in teamModel.ContestACLChange
	if err != nil || decode(r, &in) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest authorization", nil)
		return
	}
	value, err := s.teamService.BatchContestGrants(u.ID, id, in)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, value)
}
func (s *Server) contestACLHistory(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := contestPathID(r)
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest", nil)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(1, page)
	size := 20
	if raw := r.URL.Query().Get("pageSize"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			size = max(1, min(100, parsed))
		}
	}
	items, total, err := s.teamService.ContestACLHistory(u.ID, id, page, size)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
}
func (s *Server) contestACLDetail(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := contestPathID(r)
	revision, e := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil || e != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid authorization revision", nil)
		return
	}
	value, err := s.teamService.ContestACLDetail(u.ID, id, revision)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, value)
}

// Contest history uses independent revision streams for configuration and ACL.
func (s *Server) contestHistory(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := contestPathID(r)
	section := chi.URLParam(r, "section")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(1, page)
	size := 20
	if raw := r.URL.Query().Get("pageSize"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			size = max(1, min(100, parsed))
		}
	}
	if err != nil || (section != "config" && section != "acl") {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest history section", nil)
		return
	}
	if section == "acl" {
		items, total, e := s.teamService.ContestACLHistory(u.ID, id, page, size)
		if e != nil {
			s.writeTeamError(w, r, e)
			return
		}
		httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
		return
	}
	items, total, err := s.teamService.ContestConfigHistory(r.Context(), u.ID, id, page, size)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
}

func (s *Server) contestHistoryDetail(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, e := contestPathID(r)
	revision, e2 := uuid.Parse(chi.URLParam(r, "revisionId"))
	section := chi.URLParam(r, "section")
	if e != nil || e2 != nil || (section != "config" && section != "acl") {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest history revision", nil)
		return
	}
	if section == "acl" {
		value, err := s.teamService.ContestACLDetail(u.ID, id, revision)
		if err != nil {
			s.writeTeamError(w, r, err)
			return
		}
		httpx.Write(w, r, 200, value)
		return
	}
	value, err := s.teamService.ContestConfigHistoryDetail(r.Context(), u.ID, id, revision)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, value)
}

func (s *Server) contestHistoryRestore(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, e := contestPathID(r)
	revision, e2 := uuid.Parse(chi.URLParam(r, "revisionId"))
	section := chi.URLParam(r, "section")
	var input struct {
		ExpectedRevision int    `json:"expectedRevision"`
		Reason           string `json:"reason"`
	}
	if e != nil || e2 != nil || (section != "config" && section != "acl") || decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest history restore", nil)
		return
	}
	if section == "acl" {
		value, err := s.teamService.RestoreContestACL(r.Context(), u.ID, id, revision, input.ExpectedRevision, input.Reason)
		if err != nil {
			s.writeTeamError(w, r, err)
			return
		}
		httpx.Write(w, r, 200, value)
		return
	}
	target, err := s.teamService.ContestConfigHistoryDetail(r.Context(), u.ID, id, revision)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	current, ok := s.teamService.Contest(id)
	if !ok || target.Config == nil {
		s.writeTeamError(w, r, teamModel.ErrContestNotFound)
		return
	}
	problemIDs, err := s.validateContestProblems(u.ID, target.Config.Problems, current.Problems)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	value, err := s.teamService.RestoreContestConfig(r.Context(), u.ID, id, revision, input.ExpectedRevision, input.Reason, problemIDs)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, value)
}

func (s *Server) contestInvitations(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := contestPathID(r)
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest", nil)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(1, page)
	items, total, err := s.teamService.ContestInvitations(r.Context(), u.ID, id, page)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": 20})
}
func (s *Server) contestInvitationWrite(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := contestPathID(r)
	var in teamModel.ContestInvitationChange
	if err != nil || decode(r, &in) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest invitation", nil)
		return
	}
	var value teamModel.ContestInvitation
	if r.Method == "PATCH" {
		invitation, e := uuid.Parse(chi.URLParam(r, "invitationId"))
		if e != nil {
			httpx.Fail(w, r, 400, "invalid_input", "invalid invitation", nil)
			return
		}
		value, err = s.teamService.UpdateContestInvitation(r.Context(), u.ID, id, invitation, in)
	} else {
		value, err = s.teamService.CreateContestInvitation(r.Context(), u.ID, id, in)
	}
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, value)
}
func (s *Server) contestInvitationPreview(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "invitationId"))
	if err != nil {
		httpx.Fail(w, r, 404, "not_found", "invitation unavailable", nil)
		return
	}
	value, err := s.teamService.ContestInvitationPreview(r.Context(), id)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.Write(w, r, 200, value)
}
func (s *Server) contestInvitationAccept(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "invitationId"))
	var in struct {
		Password string `json:"password"`
	}
	if err != nil || decode(r, &in) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid invitation", nil)
		return
	}
	contest, err := s.teamService.AcceptContestInvitation(r.Context(), u.ID, id, in.Password)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"contestId": contest})
}

func (s *Server) contestInvitationHistory(w http.ResponseWriter, r *http.Request) {
	user, _ := s.auth.ContextUser(r.Context())
	id, e := contestPathID(r)
	inv, e2 := uuid.Parse(chi.URLParam(r, "invitationId"))
	if e != nil || e2 != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid invitation", nil)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(1, page)
	items, total, err := s.teamService.ContestInvitationHistory(r.Context(), user.ID, id, inv, page)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": 20})
}
func (s *Server) contestInvitationRestore(w http.ResponseWriter, r *http.Request) {
	user, _ := s.auth.ContextUser(r.Context())
	id, e := contestPathID(r)
	inv, e2 := uuid.Parse(chi.URLParam(r, "invitationId"))
	var in struct {
		RevisionID       uuid.UUID `json:"revisionId"`
		ExpectedRevision int       `json:"expectedRevision"`
		Reason           string    `json:"reason"`
	}
	if e != nil || e2 != nil || decode(r, &in) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid invitation revision", nil)
		return
	}
	item, err := s.teamService.RestoreContestInvitation(r.Context(), user.ID, id, inv, in.RevisionID, in.ExpectedRevision, in.Reason)
	if err != nil {
		s.writeTeamError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, item)
}
