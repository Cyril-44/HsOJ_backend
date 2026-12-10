package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
)

func (s *Server) adminContestBatches(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	status := r.URL.Query().Get("status")
	if status != "" && status != "preparing" && status != "failed" && status != "queued" && status != "running" && status != "done" && status != "terminated" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "status must be preparing, failed, queued, running, done, or terminated", nil)
		return
	}
	page, pageSize := parsePageParams(r, 50, 100)
	var createdFrom, createdBefore *time.Time
	for key, target := range map[string]**time.Time{"createdFrom": &createdFrom, "createdBefore": &createdBefore} {
		raw := strings.TrimSpace(r.URL.Query().Get(key))
		if raw == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", key+" must be an RFC3339 timestamp", nil)
			return
		}
		parsed = parsed.UTC()
		*target = &parsed
	}
	if createdFrom != nil && createdBefore != nil && !createdFrom.Before(*createdBefore) {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "createdFrom must be earlier than createdBefore", nil)
		return
	}
	items, total, err := s.judgeService.AdminContestBatches(r.Context(), actor.ID, r.URL.Query().Get("q"), status, r.URL.Query().Get("user"), createdFrom, createdBefore, page, pageSize)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "pageSize": pageSize})
}

func (s *Server) adminContestBatch(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	batchID, err := uuid.Parse(chi.URLParam(r, "batchId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid batch id", nil)
		return
	}
	opts, ok := batchReadOptions(w, r, "standings")
	if !ok {
		return
	}
	if opts.View != "standings" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "this endpoint returns standings", nil)
		return
	}
	view, err := s.judgeService.AdminContestBatch(r.Context(), actor.ID, batchID, s.auth.IsAdmin(actor.ID), opts)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) adminContestBatchLog(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	batchID, err := uuid.Parse(chi.URLParam(r, "batchId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid batch id", nil)
		return
	}
	after := int64(0)
	if raw := r.URL.Query().Get("after"); raw != "" {
		after, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || after < 0 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "after must be a non-negative cursor", nil)
			return
		}
	}
	opts, ok := batchReadOptions(w, r, "results")
	if !ok {
		return
	}
	view, err := s.judgeService.AdminContestBatchLog(r.Context(), actor.ID, batchID, after, s.auth.IsAdmin(actor.ID), opts)
	if err != nil {
		s.writeContestBatchError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}
