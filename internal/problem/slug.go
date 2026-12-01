package problem

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	teamModel "hsoj/internal/team"
)

var (
	ErrActiveTranslations     = errors.New("active translations prevent changing the problem slug")
	ErrLinkLossNotConfirmed   = errors.New("confirm that old links may stop resolving")
	ErrProblemIdentityChanged = errors.New("problem identity changed")
)

type RenameProblemInput struct {
	Slug              string    `json:"slug"`
	ExpectedProblemID uuid.UUID `json:"expectedProblemId"`
	ConfirmLinkLoss   bool      `json:"confirmLinkLoss"`
	Reason            string    `json:"reason"`
}

type RenameProblemResult struct {
	ID           uuid.UUID `json:"id"`
	PreviousSlug string    `json:"previousSlug"`
	Slug         string    `json:"slug"`
}
type DeleteProblemResult struct {
	ArchivedSlug string `json:"archivedSlug"`
}

var problemSlugSourcePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func (s *Service) RenameProblem(actor uuid.UUID, from string, input RenameProblemInput) (RenameProblemResult, error) {
	from = strings.ToLower(strings.TrimSpace(from))
	input.Slug = strings.ToLower(strings.TrimSpace(input.Slug))
	if !problemSlugSourcePattern.MatchString(from) || !validSlug(input.Slug) || from == input.Slug || input.ExpectedProblemID == uuid.Nil || strings.TrimSpace(input.Reason) == "" || !validRevisionReason(input.Reason) {
		return RenameProblemResult{}, ErrInvalidInput
	}
	if !input.ConfirmLinkLoss {
		return RenameProblemResult{}, ErrLinkLossNotConfirmed
	}
	historyReason := slugHistoryReason("rename", from, input.Slug, input.Reason)
	var result RenameProblemResult
	if s.db != nil {
		dberr := s.runDatabase(from, actor, true, "RenameProblem", input.Reason, func(rows *Service) error {
			p := rows.problemBySlugLocked(from)
			if p == nil || p.DeletedAt != nil || !rows.canLocked(actor, p, PermissionManage) {
				return ErrNotFound
			}
			if p.ID != input.ExpectedProblemID {
				return ErrProblemIdentityChanged
			}
			active, err := hasActiveTranslations(rows.transaction, p.ID, from)
			if err != nil {
				return err
			}
			if active {
				return ErrActiveTranslations
			}
			var exists bool
			if err := rows.transaction.QueryRow(`SELECT EXISTS(SELECT 1 FROM problem.problems WHERE slug=$1)`, input.Slug).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrSlugExists
			}
			result = RenameProblemResult{ID: p.ID, PreviousSlug: from, Slug: input.Slug}
			if err := rows.renameLocked(actor, p, input.Slug, historyReason); err != nil {
				return err
			}
			if _, err := rows.transaction.Exec(`UPDATE storage.files SET problem_slug=$2,updated_at=now() WHERE problem_slug=$1`, from, input.Slug); err != nil {
				return err
			}
			return rewriteContestProblemSlug(rows.transaction, from, input.Slug, actor, historyReason)
		})
		if dberr != nil {
			return RenameProblemResult{}, dberr
		}
		return result, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(from)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionManage) {
		return RenameProblemResult{}, ErrNotFound
	}
	if p.ID != input.ExpectedProblemID {
		return RenameProblemResult{}, ErrProblemIdentityChanged
	}
	if _, exists := s.problemsBySlug[input.Slug]; exists {
		return RenameProblemResult{}, ErrSlugExists
	}
	if err := s.renameLocked(actor, p, input.Slug, historyReason); err != nil {
		return RenameProblemResult{}, err
	}
	return RenameProblemResult{ID: p.ID, PreviousSlug: from, Slug: input.Slug}, nil
}

func (s *Service) renameLocked(actor uuid.UUID, p *storedProblem, to, reason string) error {
	current, ok := p.currentRevision()
	if !ok {
		return ErrInvalidCurrentRevision
	}
	now := time.Now().UTC()
	current.ID = uuid.New()
	current.RevisionNo = p.nextRevisionNo()
	current.CreatedBy = actor
	current.Reason = normalizeRevisionReason(reason)
	current.CreatedAt = now
	current.Action = "rename"
	current.OperationID = uuid.New()
	current.Branches = cloneBranches(current.Branches)
	current.TypeConfig = cloneMap(current.TypeConfig)
	old := p.Slug
	delete(s.problemsBySlug, old)
	p.Slug = to
	s.problemsBySlug[to] = p.ID
	if _, err := s.commitRevisionLocked(actor, p, current); err != nil {
		delete(s.problemsBySlug, to)
		p.Slug = old
		s.problemsBySlug[old] = p.ID
		return err
	}
	p.UpdatedAt = now
	return nil
}

func hasActiveTranslations(tx *sql.Tx, id uuid.UUID, slug string) (bool, error) {
	var active bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM translate.tasks WHERE deleted_at IS NULL AND data->'task'->>'status' IN ('pending','running') AND (data->'task'->>'problemId'=$1 OR (data->'task'->>'problemId' IS NULL AND data->'task'->>'problemSlug'=$2)))`, id.String(), slug).Scan(&active)
	return active, err
}

// rewriteContestProblemSlug updates only structured live contest references and appends
// a matching immutable config revision for each changed contest.
func rewriteContestProblemSlug(tx *sql.Tx, from, to string, actor uuid.UUID, reason string) error {
	rows, err := tx.Query(`SELECT id,parent_id,data FROM contest.contests WHERE deleted_at IS NULL AND EXISTS(SELECT 1 FROM jsonb_array_elements(data->'problems') p WHERE p->>'problemSlug'=$1) FOR UPDATE`, from)
	if err != nil {
		return err
	}
	type contestRow struct {
		id, parent string
		raw        []byte
	}
	var all []contestRow
	for rows.Next() {
		var c contestRow
		if err = rows.Scan(&c.id, &c.parent, &c.raw); err != nil {
			rows.Close()
			return err
		}
		all = append(all, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, c := range all {
		var doc map[string]json.RawMessage
		if err = json.Unmarshal(c.raw, &doc); err != nil {
			return err
		}
		var problems []map[string]json.RawMessage
		if err = json.Unmarshal(doc["problems"], &problems); err != nil {
			return err
		}
		for _, p := range problems {
			var slug string
			if err = json.Unmarshal(p["problemSlug"], &slug); err == nil && slug == from {
				p["problemSlug"], _ = json.Marshal(to)
			}
		}
		doc["problems"], err = json.Marshal(problems)
		if err != nil {
			return err
		}
		var version int
		if err = json.Unmarshal(doc["configVersion"], &version); err != nil || version < 1 {
			return fmt.Errorf("contest %s has invalid config version", c.id)
		}
		version++
		doc["configVersion"], _ = json.Marshal(version)
		raw, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		var contest teamModel.Contest
		if err = json.Unmarshal(raw, &contest); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE contest.contests SET data=$3,updated_at=now() WHERE parent_id=$1 AND id=$2`, c.parent, c.id, raw); err != nil {
			return err
		}
		var previous int
		if err = tx.QueryRow(`SELECT COALESCE(max(revision_no),0) FROM contest.config_revisions WHERE contest_id=$1`, c.id).Scan(&previous); err != nil {
			return err
		}
		if previous+1 != version {
			return fmt.Errorf("contest %s config history out of sync", c.id)
		}
		config := teamModel.ContestConfig{Name: contest.Name, Description: contest.Description, StartsAt: contest.StartsAt, EndsAt: contest.EndsAt, Format: contest.Format, ScoreBasis: contest.ScoreBasis, ScoreboardVisibility: contest.ScoreboardVisibility, OwnScoreVisible: contest.OwnScoreVisible, FreezeMinutes: contest.FreezeMinutes, PenaltyMinutes: contest.PenaltyMinutes, PenaltyMode: contest.PenaltyMode, MaxSubmissionsPerProblem: contest.MaxSubmissionsPerProblem, Problems: contest.Problems}
		configData, err := json.Marshal(config)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO contest.config_revisions(id,contest_id,revision_no,data,actor_id,reason) VALUES($1,$2,$3,$4,$5,$6)`, uuid.New(), c.id, version, configData, actor, reason); err != nil {
			return err
		}
	}
	return nil
}

// DeleteProblemWithResult archives the resource under a fresh slug, making its
// former public identifier available for a new problem while preserving identity.
func (s *Service) DeleteProblemWithResult(actor uuid.UUID, slug, reason string) (DeleteProblemResult, error) {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if !validRevisionReason(reason) {
		return DeleteProblemResult{}, ErrInvalidInput
	}
	archived := slug + "-" + uuid.NewString()
	historyReason := slugHistoryReason("delete", slug, archived, reason)
	if s.db != nil {
		var result string
		err := s.runDatabase(slug, actor, true, "DeleteProblem", reason, func(rows *Service) error {
			p := rows.problemBySlugLocked(slug)
			if p == nil || p.DeletedAt != nil || !rows.canLocked(actor, p, PermissionManage) {
				return ErrNotFound
			}
			active, err := hasActiveTranslations(rows.transaction, p.ID, slug)
			if err != nil {
				return err
			}
			if active {
				return ErrActiveTranslations
			}
			if err = rows.deleteProblemLocked(actor, p, historyReason); err != nil {
				return err
			}
			delete(rows.problemsBySlug, slug)
			p.Slug = archived
			rows.problemsBySlug[archived] = p.ID
			if _, err = rows.transaction.Exec(`UPDATE storage.files SET problem_slug=$2,updated_at=now() WHERE problem_slug=$1`, slug, archived); err != nil {
				return err
			}
			if err = rewriteContestProblemSlug(rows.transaction, slug, archived, actor, historyReason); err != nil {
				return err
			}
			result = archived
			return nil
		})
		return DeleteProblemResult{ArchivedSlug: result}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !s.canLocked(actor, p, PermissionManage) {
		return DeleteProblemResult{}, ErrNotFound
	}
	if err := s.deleteProblemLocked(actor, p, historyReason); err != nil {
		return DeleteProblemResult{}, err
	}
	delete(s.problemsBySlug, slug)
	p.Slug = archived
	s.problemsBySlug[archived] = p.ID
	return DeleteProblemResult{ArchivedSlug: archived}, nil
}

func slugHistoryReason(action, from, to, reason string) string {
	return fmt.Sprintf("%s problem slug %q -> %q; reason: %s", action, from, to, normalizeRevisionReason(reason))
}
