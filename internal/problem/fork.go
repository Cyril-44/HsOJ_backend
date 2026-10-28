package problem

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ForkFiles stages independent private file objects and rewrites the selected
// snapshot's UUIDs. The fork contains no inherited ACL, submission or lineage.
type ForkFiles func(snapshot *HistoryDetail, targetSlug, reason string) (uuid.UUID, error)

func (s *Service) Fork(actor uuid.UUID, slug string, revisionID uuid.UUID, copyFiles ForkFiles) (ProblemDetail, error) {
	snapshot, err := s.HistoryDetail(actor, slug, revisionID)
	if err != nil {
		return ProblemDetail{}, err
	}
	source, err := s.Editor(actor, slug)
	if err != nil {
		return ProblemDetail{}, err
	}
	targetSlug := slug[:min(len(slug), 80)] + "-fork-" + uuid.NewString()
	reason := fmt.Sprintf("forked from %s version %d", slug, snapshot.Revision.RevisionNo)
	var manifest uuid.UUID
	if copyFiles != nil {
		manifest, err = copyFiles(&snapshot, targetSlug, reason)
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
		detail, err := next.CreateProblem(actor, input)
		if err != nil {
			return err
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
