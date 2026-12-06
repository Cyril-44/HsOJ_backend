package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

var (
	ErrContestNotEnded      = errors.New("contest has not ended")
	ErrVirtualNotFound      = errors.New("virtual participation not found")
	ErrVirtualAlreadyActive = errors.New("virtual participation already active for this contest")
	ErrVirtualNotUpcoming   = errors.New("virtual participation has already started")
	ErrVirtualEnded         = errors.New("virtual participation has already ended")
)

type VirtualStatus string

const (
	VirtualStatusUpcoming VirtualStatus = "upcoming"
	VirtualStatusRunning  VirtualStatus = "running"
	VirtualStatusEnded    VirtualStatus = "ended"
	VirtualStatusCanceled VirtualStatus = "canceled"
)

type VirtualParticipation struct {
	ID         uuid.UUID  `json:"id"`
	ContestID  uuid.UUID  `json:"contestId"`
	UserID     uuid.UUID  `json:"userId"`
	StartsAt   time.Time  `json:"startsAt"`
	EndsAt     time.Time  `json:"endsAt"`
	CreatedAt  time.Time  `json:"createdAt"`
	CanceledAt *time.Time `json:"canceledAt,omitempty"`
}

func (v VirtualParticipation) Status(now time.Time) VirtualStatus {
	if v.CanceledAt != nil {
		return VirtualStatusCanceled
	}
	if now.Before(v.StartsAt) {
		return VirtualStatusUpcoming
	}
	if now.Before(v.EndsAt) {
		return VirtualStatusRunning
	}
	return VirtualStatusEnded
}

func (v VirtualParticipation) Running(now time.Time) bool {
	return v.Status(now) == VirtualStatusRunning
}

type VirtualParticipationView struct {
	VirtualParticipation
	Status                 VirtualStatus `json:"status"`
	ContestName            string        `json:"contestName"`
	ContestFormat          ContestFormat `json:"contestFormat"`
	ContestDurationSeconds int64         `json:"contestDurationSeconds"`
}

type VirtualScoreboardMeta struct {
	ID             uuid.UUID     `json:"id"`
	StartsAt       time.Time     `json:"startsAt"`
	EndsAt         time.Time     `json:"endsAt"`
	ElapsedSeconds int64         `json:"elapsedSeconds"`
	TotalSeconds   int64         `json:"totalSeconds"`
	Status         VirtualStatus `json:"status"`
}

func buildVirtualView(vp VirtualParticipation, c Contest, now time.Time) VirtualParticipationView {
	return VirtualParticipationView{
		VirtualParticipation:   vp,
		Status:                 vp.Status(now),
		ContestName:            c.Name,
		ContestFormat:          c.Format,
		ContestDurationSeconds: int64(c.EndsAt.Sub(c.StartsAt).Seconds()),
	}
}

func normalizeVirtualStart(requested *time.Time, now time.Time) (time.Time, error) {
	if requested == nil || requested.IsZero() {
		return now.UTC(), nil
	}
	start := requested.UTC()
	if start.Before(now.Add(-30 * time.Second)) {
		return time.Time{}, ErrInvalidInput
	}
	if start.Before(now) {
		start = now.UTC()
	}
	if start.After(now.Add(365 * 24 * time.Hour)) {
		return time.Time{}, ErrInvalidInput
	}
	return start, nil
}

func (s *Service) virtualSubmissions(contestID, virtualID uuid.UUID) []ContestSubmission {
	if s.submissions == nil {
		return nil
	}
	if src, ok := s.submissions.(VirtualSubmissionSource); ok {
		return src.VirtualContestSubmissions(contestID, virtualID)
	}
	return nil
}

func (s *Service) virtualSubmissionsInTx(tx *sql.Tx, contestID, virtualID uuid.UUID) []ContestSubmission {
	if s.submissions == nil {
		return nil
	}
	src := s.submissions
	if withTx, ok := src.(interface {
		WithTransaction(*sql.Tx) SubmissionSource
	}); ok {
		src = withTx.WithTransaction(tx)
	}
	if vsrc, ok := src.(VirtualSubmissionSource); ok {
		return vsrc.VirtualContestSubmissions(contestID, virtualID)
	}
	return nil
}

func (s *Service) CreateVirtualParticipation(actor, contestID uuid.UUID, requestedStart *time.Time, now time.Time) (VirtualParticipationView, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
		return VirtualParticipationView{}, ErrForbidden
	}
	c, ok := s.Contest(contestID)
	if !ok || c.DeletedAt != nil || !s.CanViewContest(actor, c) {
		return VirtualParticipationView{}, ErrContestNotFound
	}
	if now.Before(c.EndsAt) {
		return VirtualParticipationView{}, ErrContestNotEnded
	}
	duration := c.EndsAt.Sub(c.StartsAt)
	if duration <= 0 {
		return VirtualParticipationView{}, ErrInvalidInput
	}
	start, err := normalizeVirtualStart(requestedStart, now)
	if err != nil {
		return VirtualParticipationView{}, err
	}
	end := start.Add(duration)
	vp := VirtualParticipation{
		ID:        uuid.New(),
		ContestID: contestID,
		UserID:    actor,
		StartsAt:  start,
		EndsAt:    end,
		CreatedAt: now,
	}

	if s.db != nil {
		u, err := store.BeginUnit(s.db, context.Background(), true, actor, "ContestVirtualCreate", "")
		if err != nil {
			return VirtualParticipationView{}, err
		}
		defer u.Tx.Rollback()
		var exists bool
		if err := u.Tx.QueryRow(
			`SELECT EXISTS(SELECT 1 FROM contest.virtual_participations WHERE contest_id=$1 AND user_id=$2 AND canceled_at IS NULL AND ends_at>$3)`,
			contestID.String(), actor, now,
		).Scan(&exists); err != nil {
			return VirtualParticipationView{}, err
		}
		if exists {
			return VirtualParticipationView{}, ErrVirtualAlreadyActive
		}
		if _, err := u.Tx.Exec(
			`INSERT INTO contest.virtual_participations(id,contest_id,user_id,starts_at,ends_at,created_at,canceled_at) VALUES($1,$2,$3,$4,$5,$6,NULL)`,
			vp.ID, vp.ContestID.String(), vp.UserID, vp.StartsAt, vp.EndsAt, vp.CreatedAt,
		); err != nil {
			return VirtualParticipationView{}, err
		}
		if err := u.Tx.Commit(); err != nil {
			return VirtualParticipationView{}, err
		}
		return buildVirtualView(vp, c, now), nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.virtuals {
		if existing.ContestID == contestID && existing.UserID == actor && existing.CanceledAt == nil && existing.EndsAt.After(now) {
			return VirtualParticipationView{}, ErrVirtualAlreadyActive
		}
	}
	copyVP := vp
	s.virtuals[vp.ID] = &copyVP
	return buildVirtualView(vp, c, now), nil
}

func (s *Service) ListVirtualParticipations(actor, contestID uuid.UUID, onlyActive bool, now time.Time) ([]VirtualParticipationView, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if actor == uuid.Nil {
		return []VirtualParticipationView{}, nil
	}

	if s.db != nil {
		where := []string{"vp.user_id=$1", "vp.canceled_at IS NULL", "c.deleted_at IS NULL", "COALESCE(c.data->>'deletedAt','')=''"}
		args := []any{actor}
		if contestID != uuid.Nil {
			args = append(args, contestID.String())
			where = append(where, "vp.contest_id=$2")
		}
		if onlyActive {
			args = append(args, now)
			where = append(where, "vp.ends_at>$"+strconv.Itoa(len(args)))
		}
		rows, err := s.db.Query(
			`SELECT vp.id,vp.contest_id,vp.user_id,vp.starts_at,vp.ends_at,vp.created_at,vp.canceled_at,c.data
			 FROM contest.virtual_participations vp
			 JOIN contest.contests c ON c.id=vp.contest_id
			 WHERE `+strings.Join(where, " AND "),
			args...,
		)
		if err != nil {
			return nil, err
		}
		type scannedRow struct {
			vp VirtualParticipation
			c  Contest
		}
		scanned := []scannedRow{}
		for rows.Next() {
			var vp VirtualParticipation
			var contestIDText string
			var canceled sql.NullTime
			var rawContest []byte
			if err := rows.Scan(&vp.ID, &contestIDText, &vp.UserID, &vp.StartsAt, &vp.EndsAt, &vp.CreatedAt, &canceled, &rawContest); err != nil {
				rows.Close()
				return nil, err
			}
			cid, err := uuid.Parse(contestIDText)
			if err != nil {
				continue
			}
			vp.ContestID = cid
			if canceled.Valid {
				t := canceled.Time.UTC()
				vp.CanceledAt = &t
			}
			var c Contest
			if err := json.Unmarshal(rawContest, &c); err != nil {
				rows.Close()
				return nil, err
			}
			scanned = append(scanned, scannedRow{vp: vp, c: c})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		out := make([]VirtualParticipationView, 0, len(scanned))
		for _, item := range scanned {
			if !s.CanViewContest(actor, item.c) {
				continue
			}
			out = append(out, buildVirtualView(item.vp, item.c, now))
		}
		sortVirtualViews(out)
		return out, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []VirtualParticipationView{}
	for _, vp := range s.virtuals {
		if vp.UserID != actor || vp.CanceledAt != nil {
			continue
		}
		if contestID != uuid.Nil && vp.ContestID != contestID {
			continue
		}
		if onlyActive && !vp.EndsAt.After(now) {
			continue
		}
		c, ok := s.contests[vp.ContestID]
		if !ok || c.DeletedAt != nil || !s.CanViewContest(actor, *c) {
			continue
		}
		out = append(out, buildVirtualView(*vp, *c, now))
	}
	sortVirtualViews(out)
	return out, nil
}

func sortVirtualViews(items []VirtualParticipationView) {
	rank := func(st VirtualStatus) int {
		switch st {
		case VirtualStatusRunning:
			return 0
		case VirtualStatusUpcoming:
			return 1
		case VirtualStatusEnded:
			return 2
		default:
			return 3
		}
	}
	sort.Slice(items, func(i, j int) bool {
		ri, rj := rank(items[i].Status), rank(items[j].Status)
		if ri != rj {
			return ri < rj
		}
		if ri < 2 {
			if !items[i].EndsAt.Equal(items[j].EndsAt) {
				return items[i].EndsAt.Before(items[j].EndsAt)
			}
			return items[i].StartsAt.Before(items[j].StartsAt)
		}
		if !items[i].StartsAt.Equal(items[j].StartsAt) {
			return items[i].StartsAt.After(items[j].StartsAt)
		}
		return items[i].ID.String() < items[j].ID.String()
	})
}

func (s *Service) loadVirtualLocked(contestID, virtualID uuid.UUID) (VirtualParticipation, bool) {
	vp, ok := s.virtuals[virtualID]
	if !ok || vp.ContestID != contestID {
		return VirtualParticipation{}, false
	}
	return *vp, true
}

func (s *Service) loadVirtualRow(contestID, virtualID uuid.UUID) (VirtualParticipation, error) {
	if s.db != nil {
		var vp VirtualParticipation
		var cidText string
		var canceled sql.NullTime
		err := s.db.QueryRow(
			`SELECT id,contest_id,user_id,starts_at,ends_at,created_at,canceled_at FROM contest.virtual_participations WHERE id=$1 AND contest_id=$2`,
			virtualID, contestID.String(),
		).Scan(&vp.ID, &cidText, &vp.UserID, &vp.StartsAt, &vp.EndsAt, &vp.CreatedAt, &canceled)
		if errors.Is(err, sql.ErrNoRows) {
			return VirtualParticipation{}, ErrVirtualNotFound
		}
		if err != nil {
			return VirtualParticipation{}, err
		}
		vp.ContestID = contestID
		if canceled.Valid {
			t := canceled.Time.UTC()
			vp.CanceledAt = &t
		}
		return vp, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	vp, ok := s.loadVirtualLocked(contestID, virtualID)
	if !ok {
		return VirtualParticipation{}, ErrVirtualNotFound
	}
	return vp, nil
}

func (s *Service) GetVirtualParticipation(actor, contestID, virtualID uuid.UUID, now time.Time) (VirtualParticipationView, Contest, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	c, ok := s.Contest(contestID)
	if !ok || c.DeletedAt != nil || !s.CanViewContest(actor, c) {
		return VirtualParticipationView{}, Contest{}, ErrContestNotFound
	}
	vp, err := s.loadVirtualRow(contestID, virtualID)
	if err != nil {
		return VirtualParticipationView{}, Contest{}, err
	}
	if vp.UserID != actor && !s.identities.IsAdmin(actor) {
		return VirtualParticipationView{}, Contest{}, ErrForbidden
	}
	return buildVirtualView(vp, c, now), c, nil
}

func (s *Service) UpdateVirtualParticipation(actor, contestID, virtualID uuid.UUID, requestedStart *time.Time, cancel bool, now time.Time) (VirtualParticipationView, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	view, c, err := s.GetVirtualParticipation(actor, contestID, virtualID, now)
	if err != nil {
		return VirtualParticipationView{}, err
	}
	if view.UserID != actor && !s.identities.IsAdmin(actor) {
		return VirtualParticipationView{}, ErrForbidden
	}
	vp := view.VirtualParticipation
	if vp.CanceledAt != nil || !now.Before(vp.EndsAt) {
		return VirtualParticipationView{}, ErrVirtualEnded
	}
	if cancel {
		t := now.UTC()
		vp.CanceledAt = &t
	} else if requestedStart != nil {
		if vp.Status(now) != VirtualStatusUpcoming {
			return VirtualParticipationView{}, ErrVirtualNotUpcoming
		}
		start, err := normalizeVirtualStart(requestedStart, now)
		if err != nil {
			return VirtualParticipationView{}, err
		}
		vp.StartsAt = start
		vp.EndsAt = start.Add(c.EndsAt.Sub(c.StartsAt))
	} else {
		return VirtualParticipationView{}, ErrInvalidInput
	}

	if s.db != nil {
		u, err := store.BeginUnit(s.db, context.Background(), true, actor, "ContestVirtualUpdate", "")
		if err != nil {
			return VirtualParticipationView{}, err
		}
		defer u.Tx.Rollback()
		if _, err := u.Tx.Exec(
			`UPDATE contest.virtual_participations SET starts_at=$1,ends_at=$2,canceled_at=$3 WHERE id=$4 AND contest_id=$5`,
			vp.StartsAt, vp.EndsAt, vp.CanceledAt, vp.ID, vp.ContestID.String(),
		); err != nil {
			return VirtualParticipationView{}, err
		}
		if err := u.Tx.Commit(); err != nil {
			return VirtualParticipationView{}, err
		}
		return buildVirtualView(vp, c, now), nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.virtuals[vp.ID]
	if !ok {
		return VirtualParticipationView{}, ErrVirtualNotFound
	}
	*stored = vp
	return buildVirtualView(vp, c, now), nil
}

func (s *Service) CheckVirtualProblemRead(actor, contestID, virtualID uuid.UUID, label string, now time.Time) (ContestProblem, VirtualParticipationView, Contest, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	view, c, err := s.GetVirtualParticipation(actor, contestID, virtualID, now)
	if err != nil {
		return ContestProblem{}, VirtualParticipationView{}, Contest{}, err
	}
	if view.Status != VirtualStatusRunning {
		return ContestProblem{}, VirtualParticipationView{}, Contest{}, ErrContestNotRunning
	}
	normalized := strings.TrimSpace(label)
	for _, p := range c.Problems {
		if strings.EqualFold(p.Label, normalized) {
			return p, view, c, nil
		}
	}
	return ContestProblem{}, VirtualParticipationView{}, Contest{}, ErrContestNotFound
}

func (s *Service) ResolveVirtualSubmitTarget(actor, contestID, virtualID uuid.UUID, label string, existing int, now time.Time) (ContestProblem, VirtualParticipationView, Contest, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
		return ContestProblem{}, VirtualParticipationView{}, Contest{}, ErrForbidden
	}
	target, view, c, err := s.CheckVirtualProblemRead(actor, contestID, virtualID, label, now)
	if err != nil {
		return ContestProblem{}, VirtualParticipationView{}, Contest{}, err
	}
	if view.UserID != actor {
		return ContestProblem{}, VirtualParticipationView{}, Contest{}, ErrForbidden
	}
	cap := c.MaxSubmissionsPerProblem
	if target.MaxSubmissions > 0 && (cap == 0 || target.MaxSubmissions < cap) {
		cap = target.MaxSubmissions
	}
	if cap > 0 && existing >= cap {
		return ContestProblem{}, VirtualParticipationView{}, Contest{}, ErrSubmissionLimit
	}
	return target, view, c, nil
}

// CheckVirtualSubmission enforces virtual participation running state, cap,
// and submission-lock penalty without registering or blocking main problem bank.
func (s *Service) CheckVirtualSubmission(actor, contestID, virtualID uuid.UUID, slug string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if actor == uuid.Nil || !s.identities.IsActiveUser(actor) {
		return ErrForbidden
	}
	view, c, err := s.GetVirtualParticipation(actor, contestID, virtualID, now)
	if err != nil {
		return err
	}
	if view.UserID != actor {
		return ErrForbidden
	}
	if view.Status != VirtualStatusRunning {
		return ErrContestNotRunning
	}
	var target *ContestProblem
	for i := range c.Problems {
		if c.Problems[i].ProblemSlug == slug {
			target = &c.Problems[i]
			break
		}
	}
	if target == nil {
		return ErrContestNotFound
	}
	cap := c.MaxSubmissionsPerProblem
	if target.MaxSubmissions > 0 && (cap == 0 || target.MaxSubmissions < cap) {
		cap = target.MaxSubmissions
	}
	feed := s.virtualSubmissions(contestID, virtualID)
	count := 0
	var until time.Time
	for _, item := range feed {
		if item.UserID != actor || item.ProblemSlug != slug {
			continue
		}
		count++
		if c.PenaltyMode == "submission_lock" && c.PenaltyMinutes > 0 && penalizedContestSubmission(item) {
			finished := item.CreatedAt
			if item.FinishedAt != nil {
				finished = *item.FinishedAt
			}
			end := finished.Add(time.Duration(c.PenaltyMinutes) * time.Minute)
			if end.After(until) {
				until = end
			}
		}
	}
	if cap > 0 && count >= cap {
		return ErrSubmissionLimit
	}
	if now.Before(until) {
		return &ContestPenaltyError{Until: until}
	}
	return nil
}

// VirtualContestSubmissionAccess governs judge result visibility for virtual
// submissions: strictly private to the virtual owner (and contest managers/admins),
// respecting CSP hidden results until virtual end/cancel.
func (s *Service) VirtualContestSubmissionAccess(actor, contestID, virtualID uuid.UUID, now time.Time) (manage, results, shared, caseFiles, caseDetails bool) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	access, err := s.ContestAccess(actor, contestID, now)
	if err != nil {
		return false, false, false, false, false
	}
	c, ok := s.Contest(contestID)
	if !ok {
		return false, false, false, false, false
	}
	vp, err := s.loadVirtualRow(contestID, virtualID)
	if err != nil {
		return false, false, false, false, false
	}
	manage = access.Manage || s.identities.IsAdmin(actor)
	isOwner := actor == vp.UserID
	if !manage && !isOwner {
		return false, false, false, false, false
	}
	ended := !now.Before(vp.EndsAt) || vp.CanceledAt != nil
	return manage, manage || c.Format != FormatCSP || ended, false, manage, manage || (isOwner && !ended)
}

// VirtualScoreboard computes the time-warped real-time scoreboard for a virtual
// session, replaying official submissions up to the equivalent elapsed duration
// and merging the virtual contestant's own submissions on the same clock.
func (s *Service) VirtualScoreboard(viewer, contestID, virtualID uuid.UUID, now time.Time) (Scoreboard, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	vp, err := s.loadVirtualRow(contestID, virtualID)
	if err != nil {
		return Scoreboard{}, err
	}
	if s.db != nil {
		var dbResult Scoreboard
		var dbErr error
		err := s.runDatabase(contestID.String(), viewer, false, "VirtualScoreboard", "", func(rows *Service) error {
			dbResult, dbErr = rows.virtualScoreboardLoaded(viewer, contestID, vp, now)
			return dbErr
		})
		if err != nil {
			return Scoreboard{}, err
		}
		return dbResult, dbErr
	}
	return s.virtualScoreboardLoaded(viewer, contestID, vp, now)
}

func (s *Service) virtualScoreboardLoaded(viewer, contestID uuid.UUID, vp VirtualParticipation, now time.Time) (Scoreboard, error) {
	virtualID := vp.ID
	if vp.UserID != viewer && !s.identities.IsAdmin(viewer) {
		return Scoreboard{}, ErrForbidden
	}
	s.mu.RLock()
	c, ok := s.contests[contestID]
	if !ok || c.DeletedAt != nil {
		s.mu.RUnlock()
		return Scoreboard{}, ErrContestNotFound
	}
	decision := s.contestDecisionLocked(c, viewer)
	officialSubmissions := s.contestSubmissionsLocked(contestID)
	s.mu.RUnlock()
	if !decision.View {
		return Scoreboard{}, ErrForbidden
	}

	duration := c.EndsAt.Sub(c.StartsAt)
	if duration <= 0 {
		return Scoreboard{}, ErrInvalidInput
	}
	effectiveNow := now
	if vp.CanceledAt != nil && vp.CanceledAt.Before(effectiveNow) {
		effectiveNow = *vp.CanceledAt
	}
	elapsed := effectiveNow.Sub(vp.StartsAt)
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > duration {
		elapsed = duration
	}
	replayNow := c.StartsAt.Add(elapsed)

	status := vp.Status(now)
	ended := !now.Before(vp.EndsAt) || vp.CanceledAt != nil
	// Virtual participation simulates contestant visibility rules (no admin bypass).
	if c.ScoreboardVisibility == ScoreboardHidden && !ended {
		return Scoreboard{}, ErrScoreboardHidden
	}

	freezeStart := time.Time{}
	if c.FreezeMinutes > 0 {
		freezeStart = c.EndsAt.Add(-time.Duration(c.FreezeMinutes) * time.Minute)
	}
	cutoff := time.Time{}
	frozen := false
	if c.ScoreboardVisibility == ScoreboardFrozen && !freezeStart.IsZero() &&
		!replayNow.Before(freezeStart) && !ended {
		frozen = true
		cutoff = freezeStart
	}

	board := Scoreboard{
		ContestID:   c.ID,
		Format:      c.Format,
		GeneratedAt: now,
		Freeze:      FreezeInfo{IsFrozen: frozen},
		Virtual: &VirtualScoreboardMeta{
			ID:             vp.ID,
			StartsAt:       vp.StartsAt,
			EndsAt:         vp.EndsAt,
			ElapsedSeconds: int64(elapsed.Seconds()),
			TotalSeconds:   int64(duration.Seconds()),
			Status:         status,
		},
		Entries: []ScoreboardEntry{},
	}
	if !freezeStart.IsZero() {
		vFreezeStart := vp.EndsAt.Add(-time.Duration(c.FreezeMinutes) * time.Minute)
		vEnd := vp.EndsAt
		board.Freeze.FreezeStartedAt = &vFreezeStart
		board.Freeze.UnfrozenAt = &vEnd
	}

	byUser := map[uuid.UUID][]ContestSubmission{}
	for _, sub := range officialSubmissions {
		if sub.CreatedAt.After(replayNow) {
			continue
		}
		byUser[sub.UserID] = append(byUser[sub.UserID], sub)
	}
	for userID, items := range byUser {
		sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
		entry := buildScoreboardEntry(*c, userID, items, frozen, cutoff)
		entry.DisplayName = s.identities.DisplayName(userID)
		board.Entries = append(board.Entries, entry)
	}

	// Overlay virtual contestant submissions shifted onto [c.StartsAt, c.EndsAt).
	if !now.Before(vp.StartsAt) {
		vRaw := s.virtualSubmissions(contestID, virtualID)
		vShifted := make([]ContestSubmission, 0, len(vRaw))
		offset := vp.StartsAt.Sub(c.StartsAt)
		for _, sub := range vRaw {
			if sub.CreatedAt.After(effectiveNow) {
				continue
			}
			item := sub
			item.CreatedAt = sub.CreatedAt.Add(-offset)
			if sub.FinishedAt != nil {
				ft := sub.FinishedAt.Add(-offset)
				item.FinishedAt = &ft
			}
			vShifted = append(vShifted, item)
		}
		sort.Slice(vShifted, func(i, j int) bool { return vShifted[i].CreatedAt.Before(vShifted[j].CreatedAt) })
		vEntry := buildScoreboardEntry(*c, vp.UserID, vShifted, frozen, cutoff)
		for i := range vEntry.Problems {
			if vEntry.Problems[i].FirstSolvedAt != nil {
				realWallTime := vEntry.Problems[i].FirstSolvedAt.Add(offset)
				vEntry.Problems[i].FirstSolvedAt = &realWallTime
			}
		}
		vID := vp.ID
		vEntry.IsVirtual = true
		vEntry.VirtualParticipationID = &vID
		vEntry.DisplayName = s.identities.DisplayName(vp.UserID)
		board.Entries = append(board.Entries, vEntry)
	}

	sort.Slice(board.Entries, func(i, j int) bool {
		a, b := board.Entries[i], board.Entries[j]
		if c.Format == FormatACM {
			if a.SolvedCount != b.SolvedCount {
				return a.SolvedCount > b.SolvedCount
			}
			if a.PenaltyMinutes != b.PenaltyMinutes {
				return a.PenaltyMinutes < b.PenaltyMinutes
			}
		} else {
			if a.TotalScore != b.TotalScore {
				return a.TotalScore > b.TotalScore
			}
			if a.PenaltyMinutes != b.PenaltyMinutes {
				return a.PenaltyMinutes < b.PenaltyMinutes
			}
			if !a.lastImprovedAt.Equal(b.lastImprovedAt) {
				return a.lastImprovedAt.Before(b.lastImprovedAt)
			}
		}
		if a.UserID != b.UserID {
			return a.UserID.String() < b.UserID.String()
		}
		return !a.IsVirtual && b.IsVirtual
	})
	for i := range board.Entries {
		if i > 0 && scoreboardTied(*c, board.Entries[i-1], board.Entries[i]) {
			board.Entries[i].Rank = board.Entries[i-1].Rank
		} else {
			board.Entries[i].Rank = i + 1
		}
	}
	return board, nil
}
