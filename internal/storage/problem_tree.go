package storage

import (
	"context"
	"database/sql"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
)

// ProblemTreeGuard runs while the problem revision and file manifest are
// locked. It receives only immutable file identities removed by the planned
// operation, so case references can be checked atomically with the snapshot.
type ProblemTreeGuard func(*sql.Tx, []uuid.UUID) error

func problemTreeInput(files []FileRecord) ([]TreeEntry, map[string]FileRecord, error) {
	entries := make([]TreeEntry, 0, len(files))
	markers := make(map[string]FileRecord)
	for _, file := range files {
		if file.Category != ProblemFile || file.ID == "" || !validProblemPath(file.Path) {
			return nil, nil, ErrInvalid
		}
		if path.Base(file.Path) == ".keep" {
			directory := path.Dir(file.Path)
			if directory == "." {
				return nil, nil, ErrInvalid
			}
			if _, exists := markers[directory]; exists {
				return nil, nil, ErrInvalid
			}
			markers[directory] = file
			entries = append(entries, TreeEntry{
				ID: "dir:" + directory, Path: directory, Name: path.Base(directory),
				Kind: TreeDirectory, CreatedAt: file.CreatedAt,
			})
			continue
		}
		entries = append(entries, TreeEntry{
			ID: file.ID, Path: file.Path, Name: path.Base(file.Path), Kind: TreeFile,
			FileID: file.ID, Size: file.Size, CreatedAt: file.CreatedAt,
			ContentType: file.ContentType, Checksum: file.Checksum,
		})
	}
	return entries, markers, nil
}

func problemTreeSnapshotMatches(actual map[string]FileRecord, expected []FileRecord) bool {
	if len(actual) != len(expected) {
		return false
	}
	for _, file := range expected {
		current, ok := actual[file.Path]
		if !ok || current.ID != file.ID {
			return false
		}
	}
	return true
}

func problemTreeNewID() string { return uuid.NewString() }

// PrepareProblemFileCopy stages a fresh immutable object for one same-problem
// copy. MinIO performs a server-side copy so large test files never pass
// through API memory. The registry row is inserted later with the manifest
// inside changeProblemFiles' transaction.
func (s *Service) PrepareProblemFileCopy(
	ctx context.Context,
	source FileRecord,
	owner uuid.UUID,
	slug, name string,
) (FileRecord, error) {
	if owner == uuid.Nil || source.Category != ProblemFile || source.ProblemSlug != slug || !validProblemPath(name) {
		return FileRecord{}, ErrInvalid
	}
	record := source
	record.ID = uuid.NewString()
	record.ObjectKey = record.ID
	record.OwnerID = owner
	record.Name = name
	record.Path = name
	record.CreatedAt = time.Now().UTC()
	record.Deleted = false
	if s.client != nil {
		_, err := s.client.CopyObject(ctx,
			minio.CopyDestOptions{Bucket: s.bucket, Object: record.ObjectKey},
			minio.CopySrcOptions{Bucket: s.bucket, Object: source.ObjectKey},
		)
		if err != nil {
			return FileRecord{}, err
		}
	} else if s.db == nil {
		// In-memory storage retains fallback bytes alongside immutable metadata.
		record.content = source.content
	} else if source.Size > 0 {
		// Durable production storage always has MinIO configured. A SQL-only
		// fixture cannot faithfully clone an object it never stored.
		return FileRecord{}, ErrInvalid
	}
	return record, nil
}

func (s *Service) materializeProblemTreePlan(
	ctx context.Context,
	actor uuid.UUID,
	slug string,
	plan TreePlan,
	current []FileRecord,
	source []FileRecord,
) (map[string]FileRecord, []FileRecord, TreePlan, error) {
	byID := make(map[string]FileRecord, len(current)+len(source))
	markers := make(map[string]FileRecord)
	for _, file := range append(append([]FileRecord{}, current...), source...) {
		byID[file.ID] = file
		if path.Base(file.Path) == ".keep" {
			directory := path.Dir(file.Path)
			if directory != "." {
				if _, exists := markers[directory]; !exists || file.CreatedAt.Before(markers[directory].CreatedAt) {
					markers[directory] = file
				}
			}
		}
	}
	output := make(map[string]FileRecord, len(plan.Entries))
	staged := make([]FileRecord, 0)
	for i := range plan.Entries {
		entry := &plan.Entries[i]
		if entry.Kind != TreeFile {
			continue
		}
		original, ok := byID[entry.FileID]
		if !ok || original.Category != ProblemFile || original.ProblemSlug != slug {
			return nil, nil, TreePlan{}, ErrNotFound
		}
		file := original
		if entry.ID != entry.FileID {
			copy, err := s.PrepareProblemFileCopy(ctx, original, actor, slug, entry.Path)
			if err != nil {
				return nil, nil, TreePlan{}, err
			}
			file = copy
			staged = append(staged, file)
			entry.ID, entry.FileID = file.ID, file.ID
		}
		file.Path, file.Name = entry.Path, entry.Path
		output[file.Path] = file
	}

	// Explicit directories are stored in the existing complete-problem
	// manifest with a zero-byte .keep record. Non-empty inferred directories
	// remain implicit, so old file-space snapshots stay in the same format.
	for _, entry := range plan.Entries {
		if entry.Kind != TreeDirectory || entry.Implicit {
			continue
		}
		marker, exists := markers[entry.Path]
		if !exists {
			for _, change := range plan.Changes {
				if change.Kind != "move" || change.Before == nil || change.After == nil ||
					change.Before.Kind != TreeDirectory || change.After.Kind != TreeDirectory || change.After.Path != entry.Path {
					continue
				}
				marker, exists = markers[change.Before.Path]
				if exists {
					break
				}
			}
		}
		if !exists {
			created, err := s.PrepareProblemFile(ctx, actor, slug, path.Join(entry.Path, ".keep"), "", "text/plain")
			if err != nil {
				return nil, nil, TreePlan{}, err
			}
			marker = *created
			staged = append(staged, marker)
		}
		marker.Path, marker.Name = path.Join(entry.Path, ".keep"), path.Join(entry.Path, ".keep")
		output[marker.Path] = marker
	}

	// A copy may have cloned a marker directory but kept the generic helper's
	// original file IDs for the hidden .keep placeholder. Give copied empty
	// directories their own immutable placeholder record.
	for _, change := range plan.Changes {
		if change.Kind != "add" || change.After == nil || change.After.Kind != TreeDirectory || change.After.Implicit {
			continue
		}
		dir := change.After.Path
		markerPath := path.Join(dir, ".keep")
		if _, ok := output[markerPath]; ok {
			continue
		}
		created, err := s.PrepareProblemFile(ctx, actor, slug, markerPath, "", "text/plain")
		if err != nil {
			return nil, nil, TreePlan{}, err
		}
		output[markerPath] = *created
		staged = append(staged, *created)
	}

	for i := range plan.Entries {
		if plan.Entries[i].Kind == TreeDirectory && strings.HasPrefix(plan.Entries[i].ID, "dir:") {
			plan.Entries[i].ID = "dir:" + plan.Entries[i].Path
		}
	}
	return output, staged, plan, nil
}

func problemTreeRemovedIDs(current []FileRecord, output map[string]FileRecord) []uuid.UUID {
	after := make(map[string]bool, len(output))
	for _, file := range output {
		after[file.ID] = true
	}
	removed := make([]uuid.UUID, 0)
	seen := make(map[string]bool)
	for _, file := range current {
		if file.ID == "" || path.Base(file.Path) == ".keep" || after[file.ID] || seen[file.ID] {
			continue
		}
		id, err := uuid.Parse(file.ID)
		if err == nil {
			removed = append(removed, id)
			seen[file.ID] = true
		}
	}
	sort.Slice(removed, func(i, j int) bool { return removed[i].String() < removed[j].String() })
	return removed
}

// ApplyProblemTreeOperation commits one tree operation into the existing
// whole-problem manifest. The selected files and directories are resolved
// against one snapshot, while the expected editor revision prevents a stale
// plan from replacing work committed by another editor.
func (s *Service) ApplyProblemTreeOperation(
	ctx context.Context,
	actor uuid.UUID,
	slug string,
	operation uuid.UUID,
	op TreeOperation,
	reason string,
	guard ProblemTreeGuard,
) error {
	if operation == uuid.Nil || op.Action == "" || strings.TrimSpace(reason) == "" {
		return ErrInvalid
	}
	current, err := s.currentProblemFiles(ctx, slug)
	if err != nil {
		return err
	}
	entries, _, err := problemTreeInput(current)
	if err != nil {
		return err
	}
	plan, err := PlanTreeOperation(entries, op, problemTreeNewID, time.Now().UTC())
	if err != nil {
		return err
	}
	output, staged, plan, err := s.materializeProblemTreePlan(ctx, actor, slug, plan, current, nil)
	if err != nil {
		return err
	}
	removed := problemTreeRemovedIDs(current, output)
	return s.changeProblemFiles(ctx, actor, slug, operation, op.Action, reason, nil, staged, func(tx *sql.Tx) error {
		if guard != nil {
			return guard(tx, removed)
		}
		return nil
	}, func(files map[string]FileRecord, _ int64, _ fileQuery) error {
		if !problemTreeSnapshotMatches(files, current) {
			return ErrEditorRevisionConflict
		}
		for name := range files {
			delete(files, name)
		}
		for name, file := range output {
			files[name] = file
		}
		return nil
	})
}

// RestoreProblemTreeFiles merges selected identities from one immutable
// before/after snapshot into the latest file manifest. It never publishes a
// problem revision or changes ACL/testcase modules.
func (s *Service) RestoreProblemTreeFiles(
	ctx context.Context,
	actor uuid.UUID,
	slug string,
	operation uuid.UUID,
	sourceID uuid.UUID,
	paths []string,
	sourceFiles []FileRecord,
	replace bool,
	reason string,
	guard ProblemTreeGuard,
) error {
	if operation == uuid.Nil || sourceID == uuid.Nil || strings.TrimSpace(reason) == "" || len(paths) == 0 || len(paths) > 10000 {
		return ErrInvalid
	}
	current, err := s.currentProblemFiles(ctx, slug)
	if err != nil {
		return err
	}
	currentEntries, _, err := problemTreeInput(current)
	if err != nil {
		return err
	}
	sourceEntries, _, err := problemTreeInput(sourceFiles)
	if err != nil {
		return err
	}
	allSourceEntries, err := allProblemTreeEntries(sourceEntries)
	if err != nil {
		return err
	}
	entryIDs := make([]string, 0, len(paths))
	for _, selectedPath := range paths {
		if !validTreePath(selectedPath) {
			return ErrInvalid
		}
		found := false
		for _, entry := range allSourceEntries {
			if entry.Path == selectedPath && (entry.Kind == TreeDirectory || path.Base(entry.Path) != ".keep") {
				entryIDs = append(entryIDs, entry.ID)
				found = true
				break
			}
		}
		if !found {
			return ErrNotFound
		}
	}
	plan, err := PlanTreeRestore(currentEntries, sourceEntries, entryIDs, "", replace, problemTreeNewID, time.Now().UTC())
	if err != nil {
		return err
	}
	output, staged, _, err := s.materializeProblemTreePlan(ctx, actor, slug, plan, current, sourceFiles)
	if err != nil {
		return err
	}
	removed := problemTreeRemovedIDs(current, output)
	manifestID := sourceID
	return s.changeProblemFiles(ctx, actor, slug, operation, "restore", reason, &manifestID, staged, func(tx *sql.Tx) error {
		if guard != nil {
			return guard(tx, removed)
		}
		return nil
	}, func(files map[string]FileRecord, _ int64, _ fileQuery) error {
		if !problemTreeSnapshotMatches(files, current) {
			return ErrEditorRevisionConflict
		}
		for name := range files {
			delete(files, name)
		}
		for name, file := range output {
			files[name] = file
		}
		return nil
	})
}

// ProblemTreeChildren projects the local whole-problem working set into the
// shared browser's three-column direct-child rows. It never fetches pages of
// an unrelated resource catalog.
func ProblemTreeChildren(files []FileRecord, directory, query string) ([]TreeEntry, error) {
	entries, _, err := problemTreeInput(files)
	if err != nil {
		return nil, err
	}
	return ListTreeEntries(entries, directory, query)
}

func allProblemTreeEntries(entries []TreeEntry) ([]TreeEntry, error) {
	all := make([]TreeEntry, 0, len(entries))
	queue := []string{""}
	seen := map[string]bool{"": true}
	for len(queue) > 0 {
		directory := queue[0]
		queue = queue[1:]
		children, err := ListTreeEntries(entries, directory, "")
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			all = append(all, child)
			if child.Kind == TreeDirectory && !seen[child.Path] {
				seen[child.Path] = true
				queue = append(queue, child.Path)
			}
		}
	}
	return all, nil
}
