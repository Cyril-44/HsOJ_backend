package problem

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// FinishFork binds copied objects inside the new problem's transaction.
type FinishFork func(tx *sql.Tx, targetSlug, reason string) (uuid.UUID, error)

// ForkFiles stages independent private objects and rewrites snapshot UUIDs.
type ForkFiles func(snapshot *HistoryDetail, stagingSlug, reason string) (FinishFork, error)

func (s *Service) Fork(actor uuid.UUID, slug, targetSlug string, revisionID uuid.UUID, copyFiles ForkFiles) (ProblemDetail, error) {
	targetSlug = strings.ToLower(strings.TrimSpace(targetSlug))
	if !validSlug(targetSlug) {
		return ProblemDetail{}, ErrInvalidInput
	}
	snapshot, err := s.HistoryDetail(actor, slug, revisionID)
	if err != nil {
		return ProblemDetail{}, err
	}
	source, err := s.Editor(actor, slug)
	if err != nil {
		return ProblemDetail{}, err
	}
	if s.db != nil {
		var exists bool
		if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM problem.problems WHERE slug=$1)`, targetSlug).Scan(&exists); err != nil {
			return ProblemDetail{}, err
		}
		if exists {
			return ProblemDetail{}, ErrSlugExists
		}
	} else {
		s.mu.RLock()
		_, exists := s.problemsBySlug[targetSlug]
		s.mu.RUnlock()
		if exists {
			return ProblemDetail{}, ErrSlugExists
		}
	}
	reason := fmt.Sprintf("forked from %s version %d", slug, snapshot.Revision.RevisionNo)
	var finish FinishFork
	if copyFiles != nil {
		finish, err = copyFiles(&snapshot, "fork-"+uuid.NewString(), reason)
		if err != nil {
			return ProblemDetail{}, err
		}
	}
	input := ProblemInput{Slug: targetSlug, BankID: &source.BankID, TypeCode: snapshot.Revision.TypeCode, TypeConfig: snapshot.Revision.TypeConfig, Branches: snapshot.Revision.Branches, Tags: snapshot.Tags, Difficulty: &snapshot.Difficulty, Languages: append([]ProblemLanguage{}, snapshot.Languages...), TimeLimitMS: snapshot.Revision.TimeLimitMS, MemoryLimitKB: snapshot.Revision.MemoryLimitKB, Reason: reason}
	var result ProblemDetail
	create := func(next *Service) error {
		if !next.Can(actor, slug, PermissionEdit) {
			return ErrNotFound
		}
		var manifest uuid.UUID
		if next.transaction != nil {
			var exists bool
			if err := next.transaction.QueryRow(`SELECT EXISTS(SELECT 1 FROM problem.problems WHERE slug=$1)`, targetSlug).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrSlugExists
			}
		} else if finish != nil {
			manifest, err = finish(nil, targetSlug, reason)
			if err != nil {
				return err
			}
		}
		detail, err := next.createProblem(actor, input, slug)
		if err != nil {
			return err
		}
		if next.transaction != nil && finish != nil {
			manifest, err = finish(next.transaction, targetSlug, reason)
			if err != nil {
				return err
			}
		}
		next.mu.Lock()
		defer next.mu.Unlock()
		p := next.problems[detail.ID]
		revision := &p.revisions[0]
		revision.Action = "fork"
		revision.FileManifestID = manifest
		if manifest != uuid.Nil {
			revision.Action = "files_fork"
		}
		if snapshot.Testdata != nil {
			draft := storedDraft{TypeCode: revision.TypeCode, SubtaskMode: snapshot.Testdata.SubtaskMode, Groups: cloneDraftGroups(snapshot.Testdata.Groups), Reason: reason, UpdatedAt: time.Now().UTC(), UpdatedBy: actor}
			p.draftHistory = []storedDraft{draft}
			revision.TestdataID = uuid.New()
			next.draftComponents[revision.TestdataID] = draft
		}
		result = next.actorDetailLocked(actor, p)
		return nil
	}
	if s.db != nil {
		err = s.runDatabase(slug, actor, true, "ForkProblem", reason, create)
	} else {
		err = create(s)
	}
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return ProblemDetail{}, ErrSlugExists
		}
		return ProblemDetail{}, err
	}
	return result, nil
}

// RemapFileIDs copies JSON-based editor assets without sharing mutable maps.
// The callback only sees asset references, not arbitrary UUID-like content.
func RemapFileIDs(value any, replace func(uuid.UUID) (uuid.UUID, error)) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			if key == "fileId" {
				if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
					id, err := uuid.Parse(text)
					if err != nil {
						return nil, ErrInvalidInput
					}
					if id != uuid.Nil {
						next, err := replace(id)
						if err != nil {
							return nil, err
						}
						out[key] = next.String()
						continue
					}
				}
			}
			next, err := RemapFileIDs(item, replace)
			if err != nil {
				return nil, err
			}
			out[key] = next
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			next, err := RemapFileIDs(item, replace)
			if err != nil {
				return nil, err
			}
			out[i] = next
		}
		return out, nil
	default:
		return value, nil
	}
}
