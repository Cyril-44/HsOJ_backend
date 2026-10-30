package api

import (
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/platform/httpx"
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
	value, err := s.domainService.ContestACL(u.ID, id)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, value)
}
func (s *Server) contestACLChange(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := contestPathID(r)
	var in domain.ContestACLChange
	if err != nil || decode(r, &in) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest authorization", nil)
		return
	}
	value, err := s.domainService.BatchContestGrants(u.ID, id, in)
	if err != nil {
		s.writeDomainError(w, r, err)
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
	items, total, err := s.domainService.ContestACLHistory(u.ID, id, page, size)
	if err != nil {
		s.writeDomainError(w, r, err)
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
	value, err := s.domainService.ContestACLDetail(u.ID, id, revision)
	if err != nil {
		s.writeDomainError(w, r, err)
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
	items, total, err := s.domainService.ContestInvitations(r.Context(), u.ID, id, page)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": 20})
}
func (s *Server) contestInvitationWrite(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := contestPathID(r)
	var in domain.ContestInvitationChange
	if err != nil || decode(r, &in) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid contest invitation", nil)
		return
	}
	var value domain.ContestInvitation
	if r.Method == "PATCH" {
		invitation, e := uuid.Parse(chi.URLParam(r, "invitationId"))
		if e != nil {
			httpx.Fail(w, r, 400, "invalid_input", "invalid invitation", nil)
			return
		}
		value, err = s.domainService.UpdateContestInvitation(r.Context(), u.ID, id, invitation, in)
	} else {
		value, err = s.domainService.CreateContestInvitation(r.Context(), u.ID, id, in)
	}
	if err != nil {
		s.writeDomainError(w, r, err)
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
	value, err := s.domainService.ContestInvitationPreview(r.Context(), id)
	if err != nil {
		s.writeDomainError(w, r, err)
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
	contest, err := s.domainService.AcceptContestInvitation(r.Context(), u.ID, id, in.Password)
	if err != nil {
		s.writeDomainError(w, r, err)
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
	items, total, err := s.domainService.ContestInvitationHistory(r.Context(), user.ID, id, inv, page)
	if err != nil {
		s.writeDomainError(w, r, err)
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
	item, err := s.domainService.RestoreContestInvitation(r.Context(), user.ID, id, inv, in.RevisionID, in.ExpectedRevision, in.Reason)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, item)
}
