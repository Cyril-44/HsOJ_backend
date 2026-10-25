package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"time"

	"github.com/google/uuid"
)

const MaxDeleteBatch = 10000

// NormalizeDeleteIDs bounds work and canonicalizes UUIDs before any mutation.
func NormalizeDeleteIDs(ids []string) ([]string, error) {
	if len(ids) == 0 || len(ids) > MaxDeleteBatch {
		return nil, ErrInvalid
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil {
			return nil, ErrInvalid
		}
		key := id.String()
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out, nil
}

// DeleteNodes preserves every file/version: deleting a drive entry only hides
// its node and never invalidates another reference to the same immutable bytes.
func (s *Service) DeleteNodes(ctx context.Context, owner uuid.UUID, ids []string, reason string) error {
	ids, err := NormalizeDeleteIDs(ids)
	if err != nil {
		return err
	}
	if s.db != nil {
		return s.sqlDeleteNodes(ctx, owner, ids, reason)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		n := s.nodes[id]
		if n == nil {
			return ErrNotFound
		}
		d := s.drives[n.DriveID]
		if d.OwnerID != owner.String() {
			return ErrNotFound
		}
	}
	now := time.Now().UTC()
	for _, id := range ids {
		s.nodes[id].DeletedAt = &now
		s.nodes[id].UpdatedAt = now
	}
	return nil
}

// Waiting batch requests release their pooled connection. The active guard
// needs a read connection, so blocking every connection on the lock can stall
// all requests when a selection is submitted concurrently from several tabs.
func (s *Service) beginFileWrite(ctx context.Context) (*sql.Tx, error) {
	for {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		var locked bool
		err = tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(742103)`).Scan(&locked)
		if err == nil && locked {
			return tx, nil
		}
		tx.Rollback()
		if err != nil {
			return nil, err
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *Service) sqlDeleteNodes(ctx context.Context, actor uuid.UUID, ids []string, reason string) error {
	tx, err := s.beginFileWrite(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	sort.Strings(ids)
	rows, err := tx.QueryContext(ctx, `SELECT n.id::text FROM storage.drive_nodes n JOIN storage.drives d ON d.id=n.drive_id WHERE n.id=ANY($1::uuid[]) AND d.owner_id=$2 ORDER BY n.id FOR UPDATE OF n`, ids, actor)
	if err != nil {
		return err
	}
	found := 0
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		found++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if found != len(ids) {
		return ErrNotFound
	}
	result, err := tx.ExecContext(ctx, `UPDATE storage.drive_nodes SET deleted_at=now(),updated_at=now() WHERE id=ANY($1::uuid[]) AND deleted_at IS NULL`, ids)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count > 0 {
		detail, _ := json.Marshal(map[string]any{"nodeIds": ids, "count": count})
		_, err = tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) VALUES($1,$2,'file_delete_batch',$3,$4,$5,'hide file selection; retain immutable history',$6,$7)`, uuid.New(), "user", actor, "storage.drive_nodes", actor.String(), reason, detail)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
