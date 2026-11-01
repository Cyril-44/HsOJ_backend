package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
)

func (s *Server) submissionSharing(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "submissionId"))
	if err != nil {
		s.writeJudgeError(w, r, judge.ErrInvalidSubmission)
		return
	}
	if r.Method == http.MethodGet {
		items, err := s.judgeService.SharingHistory(r.Context(), actor.ID, id)
		if err != nil {
			s.writeJudgeError(w, r, err)
			return
		}
		httpx.Write(w, r, 200, map[string]any{"items": items})
		return
	}
	var input struct {
		ExpectedVersion *int      `json:"expectedVersion"`
		IsPublic        *bool     `json:"isPublic"`
		IsOpenSource    *bool     `json:"isOpenSource"`
		RestoreID       uuid.UUID `json:"restoreId"`
		Reason          string    `json:"reason"`
	}
	if decode(r, &input) != nil || input.ExpectedVersion == nil || input.RestoreID == uuid.Nil && (input.IsPublic == nil || input.IsOpenSource == nil) || input.RestoreID != uuid.Nil && (input.IsPublic != nil || input.IsOpenSource != nil) {
		s.writeJudgeError(w, r, judge.ErrInvalidSubmission)
		return
	}
	change := judge.SharingInput{ExpectedVersion: *input.ExpectedVersion, RestoreID: input.RestoreID, Reason: input.Reason}
	if input.IsPublic != nil {
		change.IsPublic = *input.IsPublic
	}
	if input.IsOpenSource != nil {
		change.IsOpenSource = *input.IsOpenSource
	}
	result, err := s.judgeService.UpdateSharing(r.Context(), actor.ID, id, change)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, result)
}
