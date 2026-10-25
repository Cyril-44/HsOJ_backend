package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrHistoryConflict = errors.New("problem file space changed; refresh its history")

type ProblemFileVersion struct {
	FileID string `json:"fileId"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
}
type ProblemFileChange struct {
	Kind   string              `json:"kind"`
	Before *ProblemFileVersion `json:"before,omitempty"`
	After  *ProblemFileVersion `json:"after,omitempty"`
}
type ProblemFileHistoryEntry struct {
	ID            uuid.UUID  `json:"id"`
	Revision      int64      `json:"revision"`
	FirstRevision int64      `json:"firstRevision"`
	Action        string     `json:"action"`
	ActorID       uuid.UUID  `json:"actorId"`
	ActorName     string     `json:"actorName"`
	Reason        string     `json:"reason"`
	CreatedAt     time.Time  `json:"createdAt"`
	FileCount     int        `json:"fileCount"`
	ChangeCount   int        `json:"changeCount"`
	RestoredFrom  *uuid.UUID `json:"restoredFrom,omitempty"`
}
type ProblemFileHistoryPage struct {
	Items           []ProblemFileHistoryEntry `json:"items"`
	CurrentRevision int64                     `json:"currentRevision"`
	NextCursor      int64                     `json:"nextCursor,omitempty"`
}
type ProblemFileHistoryDetail struct {
	Entry   ProblemFileHistoryEntry `json:"entry"`
	Files   []FileRecord            `json:"files"`
	Changes []ProblemFileChange     `json:"changes"`
}
type problemFileSnapshot struct {
	Entry   ProblemFileHistoryEntry
	Files   []FileRecord
	Changes []ProblemFileChange
}
type FileMove struct {
	FileID string `json:"fileId"`
	Path   string `json:"path"`
}
type fileQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type fileExec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertFile(ctx context.Context, db fileExec, f FileRecord) error {
	_, err := db.ExecContext(ctx, `INSERT INTO storage.files(id,path,object_key,content_type,size_bytes,checksum_sha256,created_by,category,owner_id,problem_slug,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$7,$9,$10,$10)`, f.ID, f.Path, f.ObjectKey, f.ContentType, f.Size, f.Checksum, f.OwnerID, f.Category, f.ProblemSlug, f.CreatedAt)
	return err
}

func validProblemPath(value string) bool {
	return value != "" && len(value) <= 4096 && !strings.HasPrefix(value, "/") && !strings.ContainsAny(value, "\\\x00\r\n") && path.Clean(value) == value && value != "." && value != ".." && !strings.HasPrefix(value, "../")
}

func snapshotFiles(ctx context.Context, db fileQuery, slug string, revision int64) ([]FileRecord, error) {
	rows, err := db.QueryContext(ctx, `SELECT f.id::text,f.category,COALESCE(f.owner_id,'00000000-0000-0000-0000-000000000000'),f.problem_slug,e.path,f.object_key,f.content_type,COALESCE(f.checksum_sha256,''),f.size_bytes,false,f.created_at FROM storage.problem_file_entries e JOIN storage.problem_file_revisions r ON r.id=e.revision_id JOIN storage.files f ON f.id=e.file_id WHERE r.problem_slug=$1 AND r.revision_no=CASE WHEN $2::bigint=-1 THEN (SELECT max(revision_no) FROM storage.problem_file_revisions WHERE problem_slug=$1) ELSE $2 END ORDER BY e.path`, slug, revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FileRecord{}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
func currentRevision(ctx context.Context, db fileQuery, slug string) (int64, error) {
	var n int64
	err := db.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0) FROM storage.problem_file_revisions WHERE problem_slug=$1`, slug).Scan(&n)
	return n, err
}
func (s *Service) currentProblemFiles(ctx context.Context, slug string) ([]FileRecord, error) {
	if s.db != nil {
		// Select the head in the same statement as its entries, so concurrent
		// commits cannot mix the file list of two revisions.
		return snapshotFiles(ctx, s.db, slug, -1)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.problemHistory[slug]
	if len(h) == 0 {
		return []FileRecord{}, nil
	}
	return append([]FileRecord{}, h[len(h)-1].Files...), nil
}

func fileChanges(before, after map[string]FileRecord) []ProblemFileChange {
	changes := []ProblemFileChange{}
	oldByID := map[string]FileRecord{}
	newByID := map[string]FileRecord{}
	for _, f := range before {
		oldByID[f.ID] = f
	}
	for _, f := range after {
		newByID[f.ID] = f
	}
	version := func(f FileRecord) *ProblemFileVersion {
		return &ProblemFileVersion{FileID: f.ID, Path: f.Path, Size: f.Size}
	}
	for name, f := range after {
		if old, ok := oldByID[f.ID]; ok && old.Path != name {
			changes = append(changes, ProblemFileChange{Kind: "move", Before: version(old), After: version(f)})
			continue
		}
		if old, ok := before[name]; ok && old.ID == f.ID {
			continue
		}
		if old, ok := before[name]; ok && newByID[old.ID].ID == "" {
			changes = append(changes, ProblemFileChange{Kind: "replace", Before: version(old), After: version(f)})
		} else {
			changes = append(changes, ProblemFileChange{Kind: "add", After: version(f)})
		}
	}
	for name, f := range before {
		if _, ok := newByID[f.ID]; ok {
			continue
		}
		if _, ok := after[name]; ok {
			continue
		}
		changes = append(changes, ProblemFileChange{Kind: "delete", Before: version(f)})
	}
	sort.Slice(changes, func(i, j int) bool {
		key := func(c ProblemFileChange) string {
			if c.After != nil {
				return c.After.Path
			}
			return c.Before.Path
		}
		return key(changes[i]) < key(changes[j])
	})
	return changes
}

// All live file-space mutations, snapshots and audit events commit together.
// Immutable object upload is staged first; failures never publish a prefix.
func (s *Service) changeProblemFiles(ctx context.Context, actor uuid.UUID, slug string, operation uuid.UUID, action, reason string, source *uuid.UUID, staged []FileRecord, guard func() error, edit func(map[string]FileRecord, int64, fileQuery) error) error {
	if actor == uuid.Nil || slug == "" || len(reason) > 2048 || operation == uuid.Nil {
		return ErrInvalid
	}
	var tx *sql.Tx
	var before []FileRecord
	var number int64
	var err error
	if s.db != nil {
		tx, err = s.beginFileWrite(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if guard != nil {
			if err = guard(); err != nil {
				return err
			}
		}
		number, err = currentRevision(ctx, tx, slug)
		if err != nil {
			return err
		}
		before, err = snapshotFiles(ctx, tx, slug, number)
		if err != nil {
			return err
		}
		var priorActor uuid.UUID
		var priorAction string
		err = tx.QueryRowContext(ctx, `SELECT actor_id,action FROM storage.problem_file_revisions WHERE problem_slug=$1 AND operation_id=$2 LIMIT 1`, slug, operation).Scan(&priorActor, &priorAction)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && (priorActor != actor || priorAction != action) {
			return ErrInvalid
		}
	} else {
		if guard != nil {
			if err = guard(); err != nil {
				return err
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		h := s.problemHistory[slug]
		if len(h) > 0 {
			number = h[len(h)-1].Entry.Revision
			before = h[len(h)-1].Files
		}
		for _, v := range h {
			if v.Entry.ID == operation && (v.Entry.ActorID != actor || v.Entry.Action != action) {
				return ErrInvalid
			}
		}
	}
	old := map[string]FileRecord{}
	next := map[string]FileRecord{}
	for _, f := range before {
		old[f.Path] = f
		next[f.Path] = f
	}
	var query fileQuery
	if tx != nil {
		query = tx
	}
	if err = edit(next, number, query); err != nil {
		return err
	}
	changes := fileChanges(old, next)
	if len(changes) == 0 && action != "restore" && action != "baseline" {
		return nil
	}
	files := make([]FileRecord, 0, len(next))
	ids := map[string]bool{}
	for name, f := range next {
		if !validProblemPath(name) || f.Category != ProblemFile || f.ProblemSlug != slug || ids[f.ID] {
			return ErrInvalid
		}
		ids[f.ID] = true
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	entry := ProblemFileHistoryEntry{ID: operation, Revision: number + 1, FirstRevision: number + 1, Action: action, ActorID: actor, Reason: reason, CreatedAt: time.Now().UTC(), FileCount: len(files), ChangeCount: len(changes), RestoredFrom: source}
	if tx == nil {
		for _, f := range staged {
			f := f
			s.files[f.ID] = &f
		}
		s.problemHistory[slug] = append(s.problemHistory[slug], problemFileSnapshot{Entry: entry, Files: files, Changes: changes})
		return nil
	}
	for _, f := range staged {
		if err = insertFile(ctx, tx, f); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	revisionID := uuid.New()
	_, err = tx.ExecContext(ctx, `INSERT INTO storage.problem_file_revisions(id,problem_slug,revision_no,operation_id,action,actor_id,reason,restored_from,file_count,changes,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, revisionID, slug, entry.Revision, operation, action, actor, reason, source, len(files), raw, entry.CreatedAt)
	if err != nil {
		return err
	}
	fileIDs := make([]string, len(files))
	paths := make([]string, len(files))
	for i, f := range files {
		fileIDs[i] = f.ID
		paths[i] = f.Path
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO storage.problem_file_entries(revision_id,file_id,path) SELECT $1,id::uuid,path FROM unnest($2::text[],$3::text[]) AS input(id,path)`, revisionID, fileIDs, paths)
	if err != nil {
		return err
	}
	detail, _ := json.Marshal(map[string]any{"operationId": operation, "revision": entry.Revision, "fileCount": len(files), "changeCount": len(changes)})
	_, err = tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) VALUES($1,'problem',$2,$3,'problem',$4,'version problem file space',$5,$6)`, uuid.New(), "file_"+action, actor, slug, reason, detail)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) CommitProblemFiles(ctx context.Context, actor uuid.UUID, slug string, operation uuid.UUID, action, reason string, records []FileRecord, guard func() error) error {
	if len(records) == 0 || len(records) > 10000 {
		return ErrInvalid
	}
	if action != "upload" && action != "import" && action != "extract" {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, f := range records {
		if f.OwnerID != actor || f.Category != ProblemFile || f.ProblemSlug != slug || f.ObjectKey != f.ID || !validProblemPath(f.Path) || seen[f.Path] {
			return ErrInvalid
		}
		seen[f.Path] = true
	}
	return s.changeProblemFiles(ctx, actor, slug, operation, action, reason, nil, records, guard, func(files map[string]FileRecord, _ int64, _ fileQuery) error {
		for _, f := range records {
			files[f.Path] = f
		}
		return nil
	})
}

func (s *Service) DeleteProblemFiles(ctx context.Context, actor uuid.UUID, slug string, ids []string, reason string, guard func() error) error {
	ids, err := NormalizeDeleteIDs(ids)
	if err != nil {
		return err
	}
	return s.changeProblemFiles(ctx, actor, slug, uuid.New(), "delete", reason, nil, nil, guard, func(files map[string]FileRecord, _ int64, db fileQuery) error {
		// Repeating a deletion is harmless, but a missing/foreign UUID rejects it.
		if db != nil {
			var found int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM storage.files WHERE id=ANY($1::uuid[]) AND category='problem_file' AND problem_slug=$2`, ids, slug).Scan(&found); err != nil {
				return err
			}
			if found != len(ids) {
				return ErrNotFound
			}
		} else {
			for _, id := range ids {
				f := s.files[id]
				if f == nil || f.Category != ProblemFile || f.ProblemSlug != slug {
					return ErrNotFound
				}
			}
		}
		selected := map[string]bool{}
		for _, id := range ids {
			selected[id] = true
		}
		for name, f := range files {
			if selected[f.ID] {
				delete(files, name)
			}
		}
		return nil
	})
}

func (s *Service) MoveProblemFiles(ctx context.Context, actor uuid.UUID, slug string, moves []FileMove, reason string, guard func() error) error {
	if len(moves) == 0 || len(moves) > 10000 {
		return ErrInvalid
	}
	return s.changeProblemFiles(ctx, actor, slug, uuid.New(), "move", reason, nil, nil, guard, func(files map[string]FileRecord, _ int64, _ fileQuery) error {
		byID := map[string]FileRecord{}
		seen := map[string]bool{}
		for _, f := range files {
			byID[f.ID] = f
		}
		for _, m := range moves {
			f, ok := byID[m.FileID]
			if !ok {
				return ErrNotFound
			}
			if seen[m.FileID] || !validProblemPath(m.Path) {
				return ErrInvalid
			}
			seen[m.FileID] = true
			delete(files, f.Path)
		}
		for _, m := range moves {
			if _, exists := files[m.Path]; exists {
				return ErrHistoryConflict
			}
			f := byID[m.FileID]
			f.Path = m.Path
			f.Name = m.Path
			files[m.Path] = f
		}
		return nil
	})
}

func (s *Service) RestoreProblemFiles(ctx context.Context, actor uuid.UUID, slug string, operation uuid.UUID, expected int64, reason string, guard func() error) error {
	if operation == uuid.Nil || expected < 0 {
		return ErrInvalid
	}
	return s.changeProblemFiles(ctx, actor, slug, uuid.New(), "restore", reason, &operation, nil, guard, func(files map[string]FileRecord, head int64, db fileQuery) error {
		if head != expected {
			return ErrHistoryConflict
		}
		var restored []FileRecord
		if db != nil {
			var revision sql.NullInt64
			if err := db.QueryRowContext(ctx, `SELECT max(revision_no) FROM storage.problem_file_revisions WHERE problem_slug=$1 AND operation_id=$2`, slug, operation).Scan(&revision); err != nil {
				return err
			}
			if !revision.Valid {
				return ErrNotFound
			}
			var err error
			restored, err = snapshotFiles(ctx, db, slug, revision.Int64)
			if err != nil {
				return err
			}
		} else {
			found := false
			for _, v := range s.problemHistory[slug] {
				if v.Entry.ID == operation {
					restored = v.Files
					found = true
				}
			}
			if !found {
				return ErrNotFound
			}
		}
		clear(files)
		for _, f := range restored {
			files[f.Path] = f
		}
		return nil
	})
}

func (s *Service) ProblemFileHistory(ctx context.Context, slug string, before int64, limit int) (ProblemFileHistoryPage, error) {
	out := ProblemFileHistoryPage{Items: []ProblemFileHistoryEntry{}}
	if limit < 1 || limit > 100 || before < 0 {
		return out, ErrInvalid
	}
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		groups := map[uuid.UUID]ProblemFileHistoryEntry{}
		for _, v := range s.problemHistory[slug] {
			out.CurrentRevision = v.Entry.Revision
			e := v.Entry
			if old, ok := groups[e.ID]; ok {
				e.FirstRevision = old.FirstRevision
				e.ChangeCount += old.ChangeCount
			}
			groups[e.ID] = e
		}
		for _, e := range groups {
			if before == 0 || e.Revision < before {
				out.Items = append(out.Items, e)
			}
		}
		sort.Slice(out.Items, func(i, j int) bool { return out.Items[i].Revision > out.Items[j].Revision })
	} else {
		// One read transaction keeps the cursor, current head and page coherent.
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			return out, err
		}
		defer tx.Rollback()
		out.CurrentRevision, err = currentRevision(ctx, tx, slug)
		if err != nil {
			return out, err
		}
		rows, err := tx.QueryContext(ctx, `WITH heads AS (SELECT operation_id,max(revision_no) AS last,min(revision_no) AS first,sum(jsonb_array_length(changes)) AS changes FROM storage.problem_file_revisions WHERE problem_slug=$1 GROUP BY operation_id) SELECT r.operation_id,r.revision_no,h.first,r.action,r.actor_id,COALESCE(u.display_name,''),r.reason,r.created_at,r.file_count,h.changes,r.restored_from FROM heads h JOIN storage.problem_file_revisions r ON r.problem_slug=$1 AND r.revision_no=h.last LEFT JOIN auth.users u ON u.id=r.actor_id WHERE ($2::bigint=0 OR h.last<$2) ORDER BY h.last DESC LIMIT $3`, slug, before, limit+1)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var e ProblemFileHistoryEntry
			if err = rows.Scan(&e.ID, &e.Revision, &e.FirstRevision, &e.Action, &e.ActorID, &e.ActorName, &e.Reason, &e.CreatedAt, &e.FileCount, &e.ChangeCount, &e.RestoredFrom); err != nil {
				rows.Close()
				return out, err
			}
			out.Items = append(out.Items, e)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, err
		}
		if err = tx.Commit(); err != nil {
			return out, err
		}
	}
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		out.NextCursor = out.Items[len(out.Items)-1].Revision
	}
	return out, nil
}

func (s *Service) ProblemFileHistoryDetail(ctx context.Context, slug string, operation uuid.UUID) (ProblemFileHistoryDetail, error) {
	out := ProblemFileHistoryDetail{Files: []FileRecord{}, Changes: []ProblemFileChange{}}
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		found := false
		for _, v := range s.problemHistory[slug] {
			if v.Entry.ID != operation {
				continue
			}
			if !found {
				out.Entry.FirstRevision = v.Entry.Revision
			}
			first := out.Entry.FirstRevision
			out.Entry = v.Entry
			out.Entry.FirstRevision = first
			out.Files = append([]FileRecord{}, v.Files...)
			out.Changes = append(out.Changes, v.Changes...)
			found = true
		}
		if !found {
			return out, ErrNotFound
		}
		out.Entry.ChangeCount = len(out.Changes)
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT r.operation_id,r.revision_no,r.action,r.actor_id,COALESCE(u.display_name,''),r.reason,r.created_at,r.file_count,r.restored_from,r.changes FROM storage.problem_file_revisions r LEFT JOIN auth.users u ON u.id=r.actor_id WHERE r.problem_slug=$1 AND r.operation_id=$2 ORDER BY r.revision_no`, slug, operation)
	if err != nil {
		return out, err
	}
	found := false
	for rows.Next() {
		var raw []byte
		var e ProblemFileHistoryEntry
		if err = rows.Scan(&e.ID, &e.Revision, &e.Action, &e.ActorID, &e.ActorName, &e.Reason, &e.CreatedAt, &e.FileCount, &e.RestoredFrom, &raw); err != nil {
			rows.Close()
			return out, err
		}
		if !found {
			out.Entry.FirstRevision = e.Revision
		}
		first := out.Entry.FirstRevision
		out.Entry = e
		out.Entry.FirstRevision = first
		var changes []ProblemFileChange
		if err = json.Unmarshal(raw, &changes); err != nil {
			rows.Close()
			return out, err
		}
		out.Changes = append(out.Changes, changes...)
		found = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if !found {
		return out, ErrNotFound
	}
	out.Files, err = snapshotFiles(ctx, tx, slug, out.Entry.Revision)
	if err != nil {
		return out, err
	}
	out.Entry.ChangeCount = len(out.Changes)
	return out, tx.Commit()
}
