package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

type TeamProfileContent struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	IconURL     string `json:"iconUrl,omitempty"`
}

type TeamProfileRevision struct {
	ID        uuid.UUID          `json:"id"`
	TeamID    uuid.UUID          `json:"teamId"`
	Revision  int                `json:"revision"`
	Profile   TeamProfileContent `json:"profile,omitempty"`
	ChangedBy uuid.UUID          `json:"changedBy"`
	Reason    string             `json:"reason"`
	CreatedAt time.Time          `json:"createdAt"`
}

func teamProfileContent(team Team) TeamProfileContent {
	return TeamProfileContent{Name: team.Name, Description: team.Description, IconURL: team.IconURL}
}

func (s *Service) UpdateTeamProfile(actor, teamID uuid.UUID, input TeamProfileContent, reason string) (Team, error) {
	if strings.TrimSpace(reason) == "" || len(reason) > 2048 || len(input.Name) == 0 || len(input.Name) > 128 || len(input.Description) > MaxTeamDescription || !validIconURL(input.IconURL) {
		return Team{}, ErrInvalidInput
	}
	name, description, icon := input.Name, input.Description, input.IconURL
	update := TeamUpdate{Name: &name, Description: &description, IconURL: &icon}
	if s.db != nil {
		var out Team
		err := s.runDatabase(teamID.String(), actor, true, "UpdateTeamProfile", reason, func(rows *Service) error {
			var err error
			out, err = rows.UpdateTeam(actor, teamID, update)
			if err == nil {
				rows.pendingTeamProfile = append(rows.pendingTeamProfile, TeamProfileRevision{ID: uuid.New(), TeamID: teamID, Profile: teamProfileContent(out), ChangedBy: actor, Reason: strings.TrimSpace(reason), CreatedAt: time.Now().UTC()})
			}
			return err
		})
		return out, err
	}
	out, err := s.UpdateTeam(actor, teamID, update)
	if err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	items := s.teamProfiles[teamID]
	items = append(items, TeamProfileRevision{ID: uuid.New(), TeamID: teamID, Revision: len(items) + 1, Profile: teamProfileContent(out), ChangedBy: actor, Reason: strings.TrimSpace(reason), CreatedAt: time.Now().UTC()})
	s.teamProfiles[teamID] = items
	return out, nil
}

func (s *Service) TeamProfileHistory(actor, teamID uuid.UUID, page, size int) ([]TeamProfileRevision, int, error) {
	if !s.IsTeamAdmin(teamID, actor) {
		return nil, 0, ErrForbidden
	}
	page, size = max(1, page), max(1, min(100, size))
	if s.db != nil {
		var total int
		if err := s.db.QueryRow(`SELECT count(*) FROM team.profile_revisions WHERE team_id=$1`, teamID.String()).Scan(&total); err != nil {
			return nil, 0, err
		}
		rows, err := s.db.Query(`SELECT id,revision_no,created_by,reason,created_at FROM team.profile_revisions WHERE team_id=$1 ORDER BY revision_no DESC LIMIT $2 OFFSET $3`, teamID.String(), size, (page-1)*size)
		if err != nil {
			return nil, 0, err
		}
		defer rows.Close()
		out := []TeamProfileRevision{}
		for rows.Next() {
			var item TeamProfileRevision
			item.TeamID = teamID
			if err := rows.Scan(&item.ID, &item.Revision, &item.ChangedBy, &item.Reason, &item.CreatedAt); err != nil {
				return nil, 0, err
			}
			out = append(out, item)
		}
		return out, total, rows.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := append([]TeamProfileRevision{}, s.teamProfiles[teamID]...)
	total := len(all)
	for i := range all {
		all[i].Profile = TeamProfileContent{}
	}
	start := min((page-1)*size, total)
	if start > 0 {
		all = all[start:]
	}
	if len(all) > size {
		all = all[:size]
	}
	return all, total, nil
}

func (s *Service) TeamProfileHistoryDetail(actor, teamID, revisionID uuid.UUID) (TeamProfileRevision, error) {
	if !s.IsTeamAdmin(teamID, actor) {
		return TeamProfileRevision{}, ErrForbidden
	}
	if s.db != nil {
		var out TeamProfileRevision
		var raw []byte
		out.TeamID = teamID
		err := s.db.QueryRow(`SELECT id,revision_no,data,created_by,reason,created_at FROM team.profile_revisions WHERE team_id=$1 AND id=$2`, teamID.String(), revisionID).Scan(&out.ID, &out.Revision, &raw, &out.ChangedBy, &out.Reason, &out.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return out, ErrNotFound
		}
		if err != nil {
			return out, err
		}
		err = json.Unmarshal(raw, &out.Profile)
		return out, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, item := range s.teamProfiles[teamID] {
		if item.ID == revisionID {
			return item, nil
		}
	}
	return TeamProfileRevision{}, ErrNotFound
}

func (s *Service) RestoreTeamProfile(actor, teamID, revisionID uuid.UUID, reason string) (Team, error) {
	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return Team{}, ErrInvalidInput
	}
	item, err := s.TeamProfileHistoryDetail(actor, teamID, revisionID)
	if err != nil {
		return Team{}, err
	}
	return s.UpdateTeamProfile(actor, teamID, item.Profile, reason)
}

func (s *Service) saveTeamProfileHistory(ctx context.Context, tx *sql.Tx) error {
	for _, item := range s.pendingTeamProfile {
		var next int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0)+1 FROM team.profile_revisions WHERE team_id=$1`, item.TeamID.String()).Scan(&next); err != nil {
			return err
		}
		data, err := json.Marshal(item.Profile)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO team.profile_revisions(id,team_id,revision_no,data,created_by,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, item.ID, item.TeamID.String(), next, data, item.ChangedBy, item.Reason, item.CreatedAt); err != nil {
			return err
		}
	}
	return nil
}
