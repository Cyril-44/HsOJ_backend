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

var ErrEditorRevisionConflict = errors.New("problem revision changed; preserve local edits before reloading")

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
type fileOperation struct {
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
type problemFileSnapshot struct {
	ManifestID uuid.UUID
	Entry      fileOperation
	Files      []FileRecord
	Changes    []ProblemFileChange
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

func snapshotFiles(ctx context.Context, db fileQuery, problemID uuid.UUID, revision int64) ([]FileRecord, error) {
	rows, err := db.QueryContext(ctx, `SELECT f.id::text,f.category,COALESCE(f.owner_id,'00000000-0000-0000-0000-000000000000'),f.problem_slug,e.path,f.object_key,f.content_type,COALESCE(f.checksum_sha256,''),f.size_bytes,false,f.created_at FROM storage.problem_file_entries e JOIN storage.problem_file_revisions r ON r.id=e.revision_id JOIN storage.files f ON f.id=e.file_id WHERE r.problem_id=$1 AND (($2::bigint=-1 AND r.id=(SELECT head.file_manifest_id FROM problem.problems p JOIN problem.revisions head ON head.id=p.current_revision_id WHERE p.id=$1)) OR ($2::bigint<>-1 AND r.revision_no=$2 AND EXISTS(SELECT 1 FROM problem.revisions pr WHERE pr.problem_id=$1 AND pr.file_manifest_id=r.id))) ORDER BY e.path`, problemID, revision)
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
func currentRevision(ctx context.Context, db fileQuery, problemID uuid.UUID) (int64, error) {
	var n int64
	err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT f.revision_no FROM problem.problems p JOIN problem.revisions r ON r.id=p.current_revision_id JOIN storage.problem_file_revisions f ON f.id=r.file_manifest_id WHERE p.id=$1),0)`, problemID).Scan(&n)
	return n, err
}
func (s *Service) currentProblemFiles(ctx context.Context, slug string) ([]FileRecord, error) {
	if s.db != nil {
		var problemID uuid.UUID
		if err := s.db.QueryRowContext(ctx, `SELECT id FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL`, slug).Scan(&problemID); err != nil {
			return nil, err
		}
		return s.ProblemFilesForProblem(ctx, problemID, slug)
	}
	return s.ProblemFilesForProblem(ctx, uuid.Nil, slug)
}

// ProblemFilesForProblem reads the current whole-problem file snapshot by
// stable identity. slug is used only by in-memory fixtures.
func (s *Service) ProblemFilesForProblem(ctx context.Context, problemID uuid.UUID, slug string) ([]FileRecord, error) {
	if slug == "" || s.db != nil && problemID == uuid.Nil {
		return nil, ErrInvalid
	}
	if s.db != nil {
		// Select the head in the same statement as its entries, so concurrent
		// commits cannot mix the file list of two revisions.
		return snapshotFiles(ctx, s.db, problemID, -1)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.problemHistory[slug]
	if s.problemFileHead != nil {
		head := s.problemFileHead(slug)
		for i := len(h) - 1; i >= 0; i-- {
			if h[i].ManifestID == head {
				return append([]FileRecord{}, h[i].Files...), nil
			}
		}
		return []FileRecord{}, nil
	}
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

func operationChangedPaths(changes []ProblemFileChange, paths map[string]bool) bool {
	for _, change := range changes {
		if change.Before != nil && paths[change.Before.Path] || change.After != nil && paths[change.After.Path] {
			return true
		}
	}
	return false
}

// All live file-space mutations, snapshots and audit events commit together.
// Immutable object upload is staged first; failures never publish a prefix.
func (s *Service) changeProblemFiles(ctx context.Context, actor uuid.UUID, slug string, operation uuid.UUID, action, reason string, source *uuid.UUID, staged []FileRecord, guard func(*sql.Tx) error, edit func(map[string]FileRecord, int64, fileQuery) error) error {
	if actor == uuid.Nil || slug == "" || len(reason) > 2048 || operation == uuid.Nil {
		return ErrInvalid
	}
	receipt := problemReceipt(ctx)
	allowRebase := receipt != nil && receipt.AllowRebase && (action == "upload" || action == "import") && len(staged) > 0
	var tx *sql.Tx
	var before []FileRecord
	var number int64
	var problemID uuid.UUID
	var err error
	if s.db != nil {
		tx, err = s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// Resolve and lock the stable problem identity before any history read or
		// write. Slug changes share this row lock, so a concurrent rename cannot
		// redirect this operation to another problem that reuses the old slug.
		err = tx.QueryRowContext(ctx, `SELECT id FROM problem.problems WHERE slug=$1 AND deleted_at IS NULL FOR UPDATE`, slug).Scan(&problemID)
		if err != nil {
			return err
		}
		if s.problemRevisionHook != nil {
			var version int
			if err == nil {
				err = tx.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0) FROM problem.section_revisions WHERE problem_id=$1 AND section='testdata'`, problemID).Scan(&version)
			}
			if err != nil {
				return err
			}
			if receipt != nil {
				if receipt.ExpectedRevision > version || receipt.ExpectedRevision != version && !allowRebase {
					return ErrEditorRevisionConflict
				}
			}
		}
		if guard != nil {
			if err = guard(tx); err != nil {
				return err
			}
		}
		number, err = currentRevision(ctx, tx, problemID)
		if err != nil {
			return err
		}
		before, err = snapshotFiles(ctx, tx, problemID, number)
		if err != nil {
			return err
		}
		var priorActor uuid.UUID
		var priorAction string
		err = tx.QueryRowContext(ctx, `SELECT actor_id,action FROM storage.problem_file_revisions WHERE problem_id=$1 AND operation_id=$2 LIMIT 1`, problemID, operation).Scan(&priorActor, &priorAction)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && (priorActor != actor || priorAction != action) {
			return ErrInvalid
		}
		if err == nil {
			incoming := map[string]bool{}
			for _, f := range staged {
				incoming[f.Path] = true
			}
			rows, queryErr := tx.QueryContext(ctx, `SELECT changes FROM storage.problem_file_revisions WHERE problem_id=$1 AND operation_id=$2`, problemID, operation)
			if queryErr != nil {
				return queryErr
			}
			for rows.Next() {
				var raw []byte
				if err = rows.Scan(&raw); err != nil {
					rows.Close()
					return err
				}
				var changes []ProblemFileChange
				if err = json.Unmarshal(raw, &changes); err != nil {
					rows.Close()
					return err
				}
				if operationChangedPaths(changes, incoming) {
					rows.Close()
					return ErrEditorRevisionConflict
				}
			}
			if err = rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
	} else {
		if guard != nil {
			if err = guard(tx); err != nil {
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
		if s.problemFileHead != nil {
			head := s.problemFileHead(slug)
			before = nil
			for _, v := range h {
				if v.ManifestID == head {
					before = v.Files
					break
				}
			}
		}
		for _, v := range h {
			if v.Entry.ID == operation && (v.Entry.ActorID != actor || v.Entry.Action != action) {
				return ErrInvalid
			}
		}
		incoming := map[string]bool{}
		for _, f := range staged {
			incoming[f.Path] = true
		}
		for _, v := range h {
			if v.Entry.ID == operation && operationChangedPaths(v.Changes, incoming) {
				return ErrEditorRevisionConflict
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
	sequence := number + 1
	if tx != nil {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(f.revision_no),0)+1 FROM storage.problem_file_revisions f WHERE f.problem_id=$1`, problemID).Scan(&sequence); err != nil {
			return err
		}
	}
	entry := fileOperation{ID: operation, Revision: sequence, FirstRevision: sequence, Action: action, ActorID: actor, Reason: reason, CreatedAt: time.Now().UTC(), FileCount: len(files), ChangeCount: len(changes), RestoredFrom: source}
	if tx == nil {
		manifest := uuid.New()
		if s.problemRevisionHook != nil {
			expected := 0
			if receipt != nil {
				expected = receipt.ExpectedRevision
				if allowRebase {
					expected = 0
				}
			}
			version, conflict, err := s.problemRevisionHook(ctx, nil, actor, slug, manifest, operation, action, reason, expected)
			if conflict {
				return ErrEditorRevisionConflict
			}
			if err != nil {
				return err
			}
			if receipt := problemReceipt(ctx); receipt != nil {
				receipt.Version = version
				receipt.BaseVersion = version - 1
			}
		}
		for _, f := range staged {
			f := f
			s.files[f.ID] = &f
		}
		s.problemHistory[slug] = append(s.problemHistory[slug], problemFileSnapshot{ManifestID: manifest, Entry: entry, Files: files, Changes: changes})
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
	_, err = tx.ExecContext(ctx, `INSERT INTO storage.problem_file_revisions(id,problem_id,problem_slug,revision_no,operation_id,action,actor_id,reason,restored_from,file_count,changes,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, revisionID, problemID, slug, entry.Revision, operation, action, actor, reason, source, len(files), raw, entry.CreatedAt)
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
	version := 0
	if s.problemRevisionHook != nil {
		expected := 0
		if receipt != nil {
			expected = receipt.ExpectedRevision
			if allowRebase {
				expected = 0
			}
		}
		var conflict bool
		version, conflict, err = s.problemRevisionHook(ctx, tx, actor, slug, revisionID, operation, action, reason, expected)
		if conflict {
			return ErrEditorRevisionConflict
		}
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if receipt := problemReceipt(ctx); receipt != nil {
		receipt.Version = version
		receipt.BaseVersion = version - 1
	}
	return nil
}

func (s *Service) CommitProblemFiles(ctx context.Context, actor uuid.UUID, slug string, operation uuid.UUID, action, reason string, records []FileRecord, guard func(*sql.Tx) error) error {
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

func (s *Service) DeleteProblemFiles(ctx context.Context, actor uuid.UUID, slug string, ids []string, reason string, guard func(*sql.Tx) error) error {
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

func (s *Service) MoveProblemFiles(ctx context.Context, actor uuid.UUID, slug string, moves []FileMove, reason string, guard func(*sql.Tx) error) error {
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
