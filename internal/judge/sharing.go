package judge

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

var ErrSharingConflict = errors.New("submission sharing changed")

// Sharing is independent of judge runs; rejudging cannot republish a record.
type SubmissionSharing struct {
	ID           uuid.UUID `json:"id"`
	Version      int       `json:"version"`
	IsPublic     bool      `json:"isPublic"`
	IsOpenSource bool      `json:"isOpenSource"`
	ChangedBy    uuid.UUID `json:"changedBy"`
	CreatedAt    time.Time `json:"createdAt"`
	Reason       string    `json:"reason,omitempty"`
	RestoredFrom uuid.UUID `json:"restoredFrom,omitempty"`
}

type SharingInput struct {
	ExpectedVersion        int
	IsPublic, IsOpenSource bool
	RestoreID              uuid.UUID
	Reason                 string
}

// Only the submission row is read/written, without judgments, jobs or artifacts.
func (s *Service) sharingOperation(ctx context.Context, actor, id uuid.UUID, write bool, reason string, run func(*StoredSubmission) error) error {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		item := s.items[id]
		if item == nil {
			return ErrSubmissionNotFound
		}
		if item.UserID != actor || item.Temporary || item.BatchID != uuid.Nil || item.ContestID != uuid.Nil {
			return ErrSubmissionForbidden
		}
		return run(item)
	}
	u, err := store.BeginUnit(s.db, ctx, write, actor, "submission.sharing", reason)
	if err != nil {
		return err
	}
	defer u.Tx.Rollback()
	raw, err := u.LoadOne("judge.submissions", "", id.String())
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSubmissionNotFound
	}
	if err != nil {
		return err
	}
	row, err := store.DecodeRow[submissionRow](raw)
	if err != nil {
		return err
	}
	item := &StoredSubmission{Submission: row.Submission, sharingHistory: row.SharingHistory}
	if item.UserID != actor || item.Temporary || item.BatchID != uuid.Nil || item.ContestID != uuid.Nil {
		return ErrSubmissionForbidden
	}
	if err = run(item); err != nil {
		return err
	}
	if !write {
		return nil
	}
	row.Submission, row.SharingHistory = item.Submission, item.sharingHistory
	return u.Save([]store.Row{store.NewRow("judge.submissions", "", id.String(), row)})
}

func (s *Service) SharingHistory(ctx context.Context, actor, id uuid.UUID) ([]SubmissionSharing, error) {
	items := []SubmissionSharing{}
	err := s.sharingOperation(ctx, actor, id, false, "", func(item *StoredSubmission) error {
		for i := len(item.sharingHistory) - 1; i >= 0; i-- {
			items = append(items, item.sharingHistory[i])
		}
		return nil
	})
	return items, err
}

func (s *Service) UpdateSharing(ctx context.Context, actor, id uuid.UUID, input SharingInput) (SubmissionSharing, error) {
	var result SubmissionSharing
	if input.ExpectedVersion < 0 || !validRevisionReason(input.Reason) {
		return result, ErrInvalidSubmission
	}
	err := s.sharingOperation(ctx, actor, id, true, input.Reason, func(item *StoredSubmission) error {
		if item.Sharing.Version != input.ExpectedVersion {
			return ErrSharingConflict
		}
		if input.RestoreID != uuid.Nil {
			found := false
			for _, revision := range item.sharingHistory {
				if revision.ID == input.RestoreID {
					input.IsPublic, input.IsOpenSource, found = revision.IsPublic, revision.IsOpenSource, true
					break
				}
			}
			if !found {
				return ErrSubmissionNotFound
			}
		}
		if input.IsOpenSource && !input.IsPublic {
			return ErrInvalidSubmission
		}
		if input.RestoreID == uuid.Nil && input.IsPublic == item.Sharing.IsPublic && input.IsOpenSource == item.Sharing.IsOpenSource {
			result = item.Sharing
			return nil
		}
		now := time.Now().UTC()
		result = SubmissionSharing{ID: uuid.New(), Version: item.Sharing.Version + 1, IsPublic: input.IsPublic, IsOpenSource: input.IsOpenSource, ChangedBy: actor, CreatedAt: now, Reason: strings.TrimSpace(input.Reason), RestoredFrom: input.RestoreID}
		item.Sharing, item.UpdatedAt = result, now
		item.sharingHistory = append(item.sharingHistory, result)
		return nil
	})
	return result, err
}
