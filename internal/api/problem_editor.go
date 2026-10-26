package api

import (
	"github.com/go-chi/chi/v5"
	"hsoj/internal/platform/httpx"
	"net/http"
)

func (s *Server) problemEditor(w http.ResponseWriter, r *http.Request) {
	user, _ := s.auth.ContextUser(r.Context())
	snapshot, err := s.problemService.Editor(user.ID, chi.URLParam(r, "slug"))
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, snapshot)
}
