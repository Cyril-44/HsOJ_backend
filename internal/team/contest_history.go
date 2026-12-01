package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"hsoj/internal/store"
)

var ErrContestConfigConflict = errors.New("contest configuration revision changed")

// verifyAuthorizedContestProblems holds problem-row share locks through commit,
// binding each newly linked slug to the problem authorized by the API preflight.
func verifyAuthorizedContestProblems(tx *sql.Tx, targets, existing []ContestProblem, expected map[string]uuid.UUID) error {
	linked := make(map[string]bool, len(existing))
	for _, item := range existing {
		linked[strings.ToLower(strings.TrimSpace(item.ProblemSlug))] = true
	}
	for _, item := range targets {
		slug := strings.ToLower(strings.TrimSpace(item.ProblemSlug))
		if linked[slug] {
			continue
		}
		id, ok := expected[slug]
		if !ok || id == uuid.Nil {
			return ErrContestConfigConflict
		}
		var actual uuid.UUID
		err := tx.QueryRow(`SELECT id FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL FOR SHARE NOWAIT`, slug).Scan(&actual)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrContestConfigConflict
		}
		if err != nil {
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg.Code == "55P03" {
				return ErrContestConfigConflict
			}
			return err
		}
		if actual != id {
			return ErrContestConfigConflict
		}
	}
	return nil
}

// ContestConfig is the independently versioned, user-editable contest
// configuration. Ownership, ACL, participants and lifecycle state are kept
// outside this snapshot.
type ContestConfig struct {
	Name                     string               `json:"name"`
	Description              string               `json:"description"`
	StartsAt                 time.Time            `json:"startsAt"`
	EndsAt                   time.Time            `json:"endsAt"`
	Format                   ContestFormat        `json:"format"`
	ScoreBasis               ScoreBasis           `json:"scoreBasis"`
	ScoreboardVisibility     ScoreboardVisibility `json:"scoreboardVisibility"`
	OwnScoreVisible          bool                 `json:"ownScoreVisible"`
	FreezeMinutes            int                  `json:"freezeMinutes"`
	PenaltyMinutes           int                  `json:"penaltyMinutes"`
	PenaltyMode              string               `json:"penaltyMode"`
	MaxSubmissionsPerProblem int                  `json:"maxSubmissionsPerProblem"`
	Problems                 []ContestProblem     `json:"problems"`
}

type ContestConfigRevision struct {
	ID        uuid.UUID      `json:"id"`
	ContestID uuid.UUID      `json:"contestId"`
	Revision  int            `json:"revision"`
	Config    *ContestConfig `json:"config,omitempty"`
	ChangedBy uuid.UUID      `json:"changedBy"`
	Reason    string         `json:"reason"`
	CreatedAt time.Time      `json:"createdAt"`
}

func contestConfig(c Contest) ContestConfig {
	problems := append([]ContestProblem(nil), c.Problems...)
	return ContestConfig{Name: c.Name, Description: c.Description, StartsAt: c.StartsAt, EndsAt: c.EndsAt,
		Format: c.Format, ScoreBasis: c.ScoreBasis, ScoreboardVisibility: c.ScoreboardVisibility,
		OwnScoreVisible: c.OwnScoreVisible, FreezeMinutes: c.FreezeMinutes,
		PenaltyMinutes: c.PenaltyMinutes,
		PenaltyMode:    c.PenaltyMode, MaxSubmissionsPerProblem: c.MaxSubmissionsPerProblem, Problems: problems}
}

func contestConfigsEqual(a, b ContestConfig) bool { return reflect.DeepEqual(a, b) }

func newContestConfigRevision(c Contest, actor uuid.UUID, reason string, revision int) ContestConfigRevision {
	config := contestConfig(c)
	return ContestConfigRevision{ID: uuid.New(), ContestID: c.ID, Revision: revision, Config: &config, ChangedBy: actor, Reason: reason, CreatedAt: time.Now().UTC()}
}

func (c ContestConfig) apply(current Contest) Contest {
	current.Name, current.Description = c.Name, c.Description
	current.StartsAt, current.EndsAt, current.Format = c.StartsAt, c.EndsAt, c.Format
	current.ScoreBasis, current.ScoreboardVisibility = c.ScoreBasis, c.ScoreboardVisibility
	current.OwnScoreVisible, current.FreezeMinutes = c.OwnScoreVisible, c.FreezeMinutes
	current.PenaltyMinutes, current.PenaltyMode = c.PenaltyMinutes, c.PenaltyMode
	current.MaxSubmissionsPerProblem = c.MaxSubmissionsPerProblem
	current.Problems = append([]ContestProblem(nil), c.Problems...)
	return current
}

func (s *Service) saveContestConfig(ctx context.Context, tx *sql.Tx) error {
	for _, revision := range s.pendingContestConfig {
		data, err := json.Marshal(revision.Config)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO contest.config_revisions(id,contest_id,revision_no,data,actor_id,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, revision.ID, revision.ContestID.String(), revision.Revision, data, revision.ChangedBy, revision.Reason, revision.CreatedAt); err != nil {
			return err
		}
	}
	return nil
}

// ContestHistory returns metadata for one immutable history section. The
// configuration section is paged independently from authorization history.
func (s *Service) ContestConfigHistory(ctx context.Context, actor, contestID uuid.UUID, page, size int) ([]ContestConfigRevision, int, error) {
	if s.db == nil {
		return nil, 0, ErrContestNotFound
	}
	u, err := store.BeginUnit(s.db, ctx, false, actor, "ContestConfigHistory", "")
	if err != nil {
		return nil, 0, err
	}
	defer u.Tx.Rollback()
	var raw []byte
	var deleted sql.NullTime
	if err = u.Tx.QueryRowContext(ctx, `SELECT data,deleted_at FROM contest.contests WHERE id=$1`, contestID.String()).Scan(&raw, &deleted); err != nil {
		return nil, 0, ErrContestNotFound
	}
	var current Contest
	if err = json.Unmarshal(raw, &current); err != nil {
		return nil, 0, err
	}
	if deleted.Valid || current.DeletedAt != nil {
		return nil, 0, ErrContestNotFound
	}
	if err = requireContestEditorTx(ctx, u.Tx, actor, contestID, current); err != nil {
		return nil, 0, err
	}
	page, size = max(1, page), max(1, min(100, size))
	var total int
	if err := u.Tx.QueryRowContext(ctx, `SELECT count(*) FROM contest.config_revisions WHERE contest_id=$1`, contestID.String()).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := u.Tx.QueryContext(ctx, `SELECT id,revision_no,actor_id,reason,created_at FROM contest.config_revisions WHERE contest_id=$1 ORDER BY revision_no DESC LIMIT $2 OFFSET $3`, contestID.String(), size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []ContestConfigRevision{}
	for rows.Next() {
		var item ContestConfigRevision
		item.ContestID = contestID
		if err := rows.Scan(&item.ID, &item.Revision, &item.ChangedBy, &item.Reason, &item.CreatedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, item)
	}
	return out, total, rows.Err()
}

func (s *Service) ContestConfigHistoryDetail(ctx context.Context, actor, contestID, revisionID uuid.UUID) (ContestConfigRevision, error) {
	if s.db == nil {
		return ContestConfigRevision{}, ErrContestNotFound
	}
	u, err := store.BeginUnit(s.db, ctx, false, actor, "ContestConfigHistoryDetail", "")
	if err != nil {
		return ContestConfigRevision{}, err
	}
	defer u.Tx.Rollback()
	var currentRaw []byte
	var deleted sql.NullTime
	if err = u.Tx.QueryRowContext(ctx, `SELECT data,deleted_at FROM contest.contests WHERE id=$1`, contestID.String()).Scan(&currentRaw, &deleted); err != nil {
		return ContestConfigRevision{}, ErrContestNotFound
	}
	var current Contest
	if err = json.Unmarshal(currentRaw, &current); err != nil {
		return ContestConfigRevision{}, err
	}
	if deleted.Valid || current.DeletedAt != nil {
		return ContestConfigRevision{}, ErrContestNotFound
	}
	if err = requireContestEditorTx(ctx, u.Tx, actor, contestID, current); err != nil {
		return ContestConfigRevision{}, err
	}
	var out ContestConfigRevision
	var raw []byte
	out.ID = revisionID
	out.ContestID = contestID
	err = u.Tx.QueryRowContext(ctx, `SELECT revision_no,data,actor_id,reason,created_at FROM contest.config_revisions WHERE id=$1 AND contest_id=$2`, revisionID, contestID.String()).Scan(&out.Revision, &raw, &out.ChangedBy, &out.Reason, &out.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrContestNotFound
	}
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out.Config)
	return out, err
}

func beginContestConfigUnit(db *sql.DB, ctx context.Context, actor, contestID uuid.UUID, reason string) (*store.Unit, error) {
	return store.BeginUnit(db, ctx, true, actor, "ContestConfigRestore", reason)
}

func requireContestEditorTx(ctx context.Context, tx *sql.Tx, actor, contestID uuid.UUID, c Contest) error {
	var allowed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM auth.users u JOIN contest.contests c ON c.id=$1
		WHERE u.id=$2 AND u.is_active AND c.deleted_at IS NULL AND (
		 c.data->>'createdBy'=$2::text OR u.role='admin' OR (
		  NOT EXISTS(SELECT 1 FROM contest.acl_entries d WHERE d.revision_id=(c.data->>'aclRevisionId')::uuid AND d.effect='deny' AND d.permission='view' AND (d.expires_at IS NULL OR d.expires_at>now()) AND (d.user_id=u.id OR d.sitewide OR d.team_id IN (SELECT m.parent_id FROM team.members m WHERE m.id=u.id::text AND m.deleted_at IS NULL AND NOT EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL))))
		  AND NOT EXISTS(SELECT 1 FROM contest.acl_entries d WHERE d.revision_id=(c.data->>'aclRevisionId')::uuid AND d.effect='deny' AND d.permission='edit' AND (d.expires_at IS NULL OR d.expires_at>now()) AND (d.user_id=u.id OR d.sitewide OR d.team_id IN (SELECT m.parent_id FROM team.members m WHERE m.id=u.id::text AND m.deleted_at IS NULL AND NOT EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL))))
		  AND EXISTS(SELECT 1 FROM contest.acl_entries a LEFT JOIN team.members m ON m.parent_id=a.team_id::text AND m.id=u.id::text AND m.deleted_at IS NULL AND NOT EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=m.parent_id AND b.id=m.id AND b.deleted_at IS NULL) WHERE a.revision_id=(c.data->>'aclRevisionId')::uuid AND a.effect='allow' AND a.permission='edit' AND (a.expires_at IS NULL OR a.expires_at>now()) AND (a.user_id=u.id OR a.sitewide OR (m.id IS NOT NULL AND (cardinality(a.team_roles)=0 OR m.data#>>'{}'=ANY(a.team_roles)))))
		 )
	))`, contestID.String(), actor).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}

// RestoreContestConfig appends a new revision, applying only the historical
// configuration tuple to the latest contest row.
func (s *Service) RestoreContestConfig(ctx context.Context, actor, contestID, revisionID uuid.UUID, expected int, reason string, authorizedProblemIDs map[string]uuid.UUID) (ContestConfigRevision, error) {
	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return ContestConfigRevision{}, ErrInvalidInput
	}
	if s.db == nil {
		return ContestConfigRevision{}, ErrContestNotFound
	}
	u, err := beginContestConfigUnit(s.db, ctx, actor, contestID, reason)
	if err != nil {
		return ContestConfigRevision{}, err
	}
	defer u.Tx.Rollback()
	var currentRaw []byte
	var deleted sql.NullTime
	if err = u.Tx.QueryRowContext(ctx, `SELECT data,deleted_at FROM contest.contests WHERE id=$1 FOR UPDATE`, contestID.String()).Scan(&currentRaw, &deleted); err != nil {
		return ContestConfigRevision{}, ErrContestNotFound
	}
	var current Contest
	if err = json.Unmarshal(currentRaw, &current); err != nil {
		return ContestConfigRevision{}, err
	}
	if deleted.Valid || current.DeletedAt != nil {
		return ContestConfigRevision{}, ErrContestNotFound
	}
	if err = requireContestEditorTx(ctx, u.Tx, actor, contestID, current); err != nil {
		return ContestConfigRevision{}, err
	}
	var latest int
	if err = u.Tx.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0) FROM contest.config_revisions WHERE contest_id=$1`, contestID.String()).Scan(&latest); err != nil {
		return ContestConfigRevision{}, err
	}
	if latest != expected {
		return ContestConfigRevision{}, ErrContestConfigConflict
	}
	var targetRaw []byte
	if err = u.Tx.QueryRowContext(ctx, `SELECT data FROM contest.config_revisions WHERE id=$1 AND contest_id=$2`, revisionID, contestID.String()).Scan(&targetRaw); err != nil {
		return ContestConfigRevision{}, ErrContestNotFound
	}
	var config ContestConfig
	if err = json.Unmarshal(targetRaw, &config); err != nil {
		return ContestConfigRevision{}, err
	}
	if err = verifyAuthorizedContestProblems(u.Tx, config.Problems, current.Problems, authorizedProblemIDs); err != nil {
		return ContestConfigRevision{}, err
	}
	if contestConfigsEqual(contestConfig(current), config) {
		var head ContestConfigRevision
		head.ContestID = contestID
		var headData []byte
		if err = u.Tx.QueryRowContext(ctx, `SELECT id,revision_no,data,actor_id,reason,created_at FROM contest.config_revisions WHERE contest_id=$1 ORDER BY revision_no DESC LIMIT 1`, contestID.String()).Scan(&head.ID, &head.Revision, &headData, &head.ChangedBy, &head.Reason, &head.CreatedAt); err != nil {
			return ContestConfigRevision{}, err
		}
		if err = json.Unmarshal(headData, &head.Config); err != nil {
			return ContestConfigRevision{}, err
		}
		return head, nil
	}
	current = config.apply(current)
	current.ConfigRevision = latest + 1
	newData, err := json.Marshal(current)
	if err != nil {
		return ContestConfigRevision{}, err
	}
	if _, err = u.Tx.ExecContext(ctx, `UPDATE contest.contests SET data=$2,updated_at=now() WHERE id=$1`, contestID.String(), newData); err != nil {
		return ContestConfigRevision{}, err
	}
	item := ContestConfigRevision{ID: uuid.New(), ContestID: contestID, Revision: latest + 1, Config: &config, ChangedBy: actor, Reason: reason, CreatedAt: time.Now().UTC()}
	data, _ := json.Marshal(config)
	if _, err = u.Tx.ExecContext(ctx, `INSERT INTO contest.config_revisions(id,contest_id,revision_no,data,actor_id,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, item.ID, contestID.String(), item.Revision, data, actor, reason, item.CreatedAt); err != nil {
		return ContestConfigRevision{}, err
	}
	if err = u.Tx.Commit(); err != nil {
		return ContestConfigRevision{}, err
	}
	return item, nil
}
