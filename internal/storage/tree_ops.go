package storage

import (
	"errors"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

type treePlanningError string

func (e treePlanningError) Error() string { return string(e) }
func (treePlanningError) Unwrap() error   { return ErrHistoryConflict }

var (
	ErrTreeCollision          error = treePlanningError("tree destination already exists")
	ErrTreeCycle              error = treePlanningError("directory destination is inside itself")
	ErrDriveRevisionConflict        = errors.New("personal drive revision changed")
	ErrDriveOperationConflict       = errors.New("drive operation identifier was reused")
	ErrDrivePendingUpload           = errors.New("drive operation has unresolved upload conflicts")
)

// TreeEntryKind distinguishes a persistent directory from a file reference.
// Problem file spaces may synthesize non-empty directories from file paths;
// personal drives persist directories, including empty ones.
type TreeEntryKind string

const (
	TreeFile      TreeEntryKind = "file"
	TreeDirectory TreeEntryKind = "directory"
)

// TreeEntry is the storage-neutral row exposed by the file manager. Path is a
// canonical path relative to the drive root. FileID names an immutable object
// in storage.files and is empty for directories.
type TreeEntry struct {
	ID          string        `json:"id"`
	Path        string        `json:"path"`
	Name        string        `json:"name"`
	Kind        TreeEntryKind `json:"kind"`
	FileID      string        `json:"fileId,omitempty"`
	Size        int64         `json:"size"`
	CreatedAt   time.Time     `json:"createdAt"`
	ContentType string        `json:"contentType,omitempty"`
	Checksum    string        `json:"checksum,omitempty"`
	// Implicit marks a directory synthesized from a file path. It is not part
	// of the REST representation or a personal-drive persistence field.
	Implicit bool `json:"-"`
}

// TreeOperation describes one atomic tree transformation. Additions are used
// by upload and extraction adapters after all bytes have been staged and
// validated. For those actions, each addition path is relative to
// DestinationPath (or is a basename when Path is empty).
type TreeOperation struct {
	Action          string      `json:"action"`
	EntryIDs        []string    `json:"entryIds,omitempty"`
	DestinationPath string      `json:"destinationPath,omitempty"`
	Name            string      `json:"name,omitempty"`
	Replace         bool        `json:"replace,omitempty"`
	Additions       []TreeEntry `json:"-"`
}

type TreeChange struct {
	Kind   string     `json:"kind"`
	Before *TreeEntry `json:"before,omitempty"`
	After  *TreeEntry `json:"after,omitempty"`
}

type TreePlan struct {
	Entries []TreeEntry  `json:"entries"`
	Changes []TreeChange `json:"changes"`
}

// PlanTreeOperation applies a single all-or-nothing operation to a complete
// tree snapshot. newID is used for directories and copied entry identities;
// same-drive copies retain the immutable file UUID in FileID. Adapters which
// require independent object UUIDs (problem-file space) clone copied records
// and replace FileID after planning.
func PlanTreeOperation(current []TreeEntry, op TreeOperation, newID func() string, now time.Time) (TreePlan, error) {
	entries, err := normalizeTree(current)
	if err != nil {
		return TreePlan{}, err
	}
	if !validTreeDirectory(op.DestinationPath) {
		return TreePlan{}, ErrInvalid
	}
	if op.DestinationPath != "" && !isDirectoryPath(entries, op.DestinationPath) {
		return TreePlan{}, ErrNotFound
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if newID == nil {
		return TreePlan{}, ErrInvalid
	}
	before := cloneTree(entries)

	switch op.Action {
	case "mkdir":
		if len(op.EntryIDs) != 0 || len(op.Additions) != 0 || !validTreeName(op.Name) {
			return TreePlan{}, ErrInvalid
		}
		p := treeJoin(op.DestinationPath, op.Name)
		if findTreePath(entries, p) >= 0 {
			return TreePlan{}, ErrTreeCollision
		}
		id := newID()
		if id == "" || findTreeID(entries, id) >= 0 {
			return TreePlan{}, ErrInvalid
		}
		entries = append(entries, TreeEntry{ID: id, Path: p, Name: op.Name, Kind: TreeDirectory, CreatedAt: now})
	case "upload", "extract":
		if len(op.Additions) == 0 || len(op.EntryIDs) != 0 || op.Name != "" {
			return TreePlan{}, ErrInvalid
		}
		entries, err = addTreeEntries(entries, op.Additions, op.DestinationPath, op.Replace, newID, now)
		if err != nil {
			return TreePlan{}, err
		}
	case "rename", "move", "copy", "delete":
		if len(op.Additions) != 0 || (op.Action == "rename" && (len(op.EntryIDs) != 1 || !validTreeName(op.Name))) ||
			(op.Action != "rename" && op.Name != "") || len(op.EntryIDs) == 0 {
			return TreePlan{}, ErrInvalid
		}
		roots, err := selectedTreeRoots(entries, op.EntryIDs)
		if err != nil {
			return TreePlan{}, err
		}
		if op.Action == "delete" {
			entries = removeTreeRoots(entries, roots)
			break
		}
		if op.Action == "rename" {
			parent := treeParent(roots[0].Path)
			if parent != "" && !isDirectoryPath(entries, parent) {
				return TreePlan{}, ErrNotFound
			}
			op.DestinationPath = parent
		}
		if op.Action == "move" || op.Action == "copy" {
			if op.DestinationPath != "" && !isDirectoryPath(entries, op.DestinationPath) {
				return TreePlan{}, ErrNotFound
			}
		}
		for _, root := range roots {
			if (op.Action == "move" || op.Action == "rename" || op.Action == "copy") &&
				root.Kind == TreeDirectory && pathContains(root.Path, op.DestinationPath) {
				return TreePlan{}, ErrTreeCycle
			}
		}
		moving := op.Action == "move" || op.Action == "rename"
		targets := make([]TreeEntry, 0, len(entries))
		for _, root := range roots {
			var targetRoot string
			if op.Action == "rename" {
				targetRoot = treeJoin(op.DestinationPath, op.Name)
			} else {
				targetRoot = treeJoin(op.DestinationPath, root.Name)
			}
			for _, source := range subtreeFor(entries, root) {
				copy := source
				rel := strings.TrimPrefix(source.Path, root.Path)
				rel = strings.TrimPrefix(rel, "/")
				if rel == "" {
					copy.Path = targetRoot
				} else {
					copy.Path = treeJoin(targetRoot, rel)
				}
				copy.Name = path.Base(copy.Path)
				if moving {
					if copy.Implicit {
						copy.ID = "dir:" + copy.Path
					}
				} else {
					copy.ID = newID()
					if copy.ID == "" {
						return TreePlan{}, ErrInvalid
					}
					copy.CreatedAt = now
				}
				targets = append(targets, copy)
			}
		}
		if moving {
			entries = removeTreeRoots(entries, roots)
		}
		entries, err = mergeTreeTargets(entries, targets, op.Replace)
		if err != nil {
			return TreePlan{}, err
		}
	default:
		return TreePlan{}, ErrInvalid
	}

	entries, err = normalizeTree(entries)
	if err != nil {
		return TreePlan{}, err
	}
	return makeTreePlan(before, entries), nil
}

// PlanTreeRestore merges selected entries from a historical snapshot into the
// latest snapshot. Existing IDs are restored in place; unrelated current
// entries remain, including children added to a selected directory after the
// historical snapshot. If a selected live directory has moved, those newer
// children move with it to the restored directory path. destinationPath
// relocates each selected root while retaining its subtree layout. source is
// expected to be the requested before/after snapshot, chosen by the adapter.
func PlanTreeRestore(current, source []TreeEntry, entryIDs []string, destinationPath string, replace bool, newID func() string, now time.Time) (TreePlan, error) {
	latest, err := normalizeTree(current)
	if err != nil {
		return TreePlan{}, err
	}
	historical, err := normalizeTree(source)
	if err != nil {
		return TreePlan{}, err
	}
	if !validTreeDirectory(destinationPath) {
		return TreePlan{}, ErrInvalid
	}
	if destinationPath != "" && !isDirectoryPath(latest, destinationPath) {
		return TreePlan{}, ErrNotFound
	}
	if len(entryIDs) == 0 {
		return TreePlan{}, ErrInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if newID == nil {
		return TreePlan{}, ErrInvalid
	}
	roots, err := selectedTreeRoots(historical, entryIDs)
	if err != nil {
		return TreePlan{}, err
	}
	before := cloneTree(latest)
	// The selected historical snapshot defines which IDs and subtree children
	// are restored. For a live selected directory, preserve newer children that
	// are absent from the source and rebase them with the directory.
	selectedIDs := make(map[string]bool, len(entryIDs))
	for _, root := range roots {
		for _, entry := range subtreeFor(historical, root) {
			selectedIDs[entry.ID] = true
		}
	}
	preservedCurrentChildren := make([]TreeEntry, 0)
	removeCurrentSubtrees := make([]string, 0)
	for _, root := range roots {
		if currentAt := findTreeID(latest, root.ID); currentAt >= 0 && root.Kind == TreeDirectory {
			livePath := latest[currentAt].Path
			removeCurrentSubtrees = append(removeCurrentSubtrees, livePath)
			targetPath := root.Path
			if destinationPath != "" {
				targetPath = treeJoin(destinationPath, root.Name)
			}
			for _, live := range latest {
				if live.Path == livePath || !pathContains(livePath, live.Path) || selectedIDs[live.ID] {
					continue
				}
				preserved := live
				rel := strings.TrimPrefix(live.Path, livePath)
				rel = strings.TrimPrefix(rel, "/")
				preserved.Path = treeJoin(targetPath, rel)
				preserved.Name = path.Base(preserved.Path)
				if preserved.Implicit {
					preserved.ID = "dir:" + preserved.Path
				}
				preservedCurrentChildren = append(preservedCurrentChildren, preserved)
			}
		}
	}
	for i := len(latest) - 1; i >= 0; i-- {
		remove := selectedIDs[latest[i].ID]
		for _, p := range removeCurrentSubtrees {
			remove = remove || latest[i].Path == p || pathContains(p, latest[i].Path)
		}
		if remove {
			latest = append(latest[:i], latest[i+1:]...)
		}
	}
	targets := make([]TreeEntry, 0)
	targets = append(targets, preservedCurrentChildren...)
	for _, root := range roots {
		targetRoot := root.Path
		if destinationPath != "" {
			targetRoot = treeJoin(destinationPath, root.Name)
		}
		for _, entry := range subtreeFor(historical, root) {
			restored := entry
			rel := strings.TrimPrefix(entry.Path, root.Path)
			rel = strings.TrimPrefix(rel, "/")
			if rel == "" {
				restored.Path = targetRoot
			} else {
				restored.Path = treeJoin(targetRoot, rel)
			}
			restored.Name = path.Base(restored.Path)
			if restored.Implicit {
				restored.ID = "dir:" + restored.Path
			}
			targets = append(targets, restored)
		}
	}
	latest, err = mergeTreeTargets(latest, targets, replace)
	if err != nil {
		return TreePlan{}, err
	}
	latest, err = normalizeTree(latest)
	if err != nil {
		return TreePlan{}, err
	}
	return makeTreePlan(before, latest), nil
}

// ListTreeEntries returns the sorted direct children of directory. Missing
// parent rows are synthesized from paths, which lets problem file manifests
// use implicit folders while personal drive snapshots persist folder entries.
func ListTreeEntries(entries []TreeEntry, directory, query string) ([]TreeEntry, error) {
	if !validTreeDirectory(directory) {
		return nil, ErrInvalid
	}
	all, err := normalizeTree(entries)
	if err != nil {
		return nil, err
	}
	if directory != "" && !isDirectoryPath(all, directory) {
		return nil, ErrNotFound
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	out := make([]TreeEntry, 0)
	for _, entry := range all {
		if treeParent(entry.Path) != directory {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(entry.Name), needle) {
			continue
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind == TreeDirectory
		}
		a, b := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if a != b {
			return a < b
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func normalizeTree(input []TreeEntry) ([]TreeEntry, error) {
	byPath := make(map[string]TreeEntry, len(input))
	byID := make(map[string]bool, len(input))
	for _, raw := range input {
		e := raw
		if e.ID == "" || byID[e.ID] || !validTreePath(e.Path) || !validTreeName(e.Name) || path.Base(e.Path) != e.Name ||
			(e.Kind != TreeFile && e.Kind != TreeDirectory) || e.Size < 0 || !utf8.ValidString(e.Name) {
			return nil, ErrInvalid
		}
		if e.Kind == TreeFile && e.FileID == "" || e.Kind == TreeDirectory && e.FileID != "" {
			return nil, ErrInvalid
		}
		if _, exists := byPath[e.Path]; exists {
			return nil, ErrInvalid
		}
		byPath[e.Path] = e
		byID[e.ID] = true
	}
	// Ensure every parent exists and is a directory. Missing ancestors are the
	// implicit directories used by problem-file manifests.
	created := make(map[string]TreeEntry)
	for _, e := range input {
		for parent := treeParent(e.Path); parent != ""; parent = treeParent(parent) {
			if old, exists := byPath[parent]; exists {
				if old.Kind != TreeDirectory {
					return nil, ErrInvalid
				}
				continue
			}
			if old, exists := created[parent]; exists {
				if e.CreatedAt.Before(old.CreatedAt) {
					old.CreatedAt = e.CreatedAt
					created[parent] = old
				}
				continue
			}
			created[parent] = TreeEntry{ID: "dir:" + parent, Path: parent, Name: path.Base(parent), Kind: TreeDirectory, CreatedAt: e.CreatedAt, Implicit: true}
		}
	}
	for p, dir := range created {
		if byID[dir.ID] {
			// An explicitly persisted directory can only occupy its own path.
			if existing, ok := byPath[p]; !ok || existing.ID != dir.ID {
				return nil, ErrInvalid
			}
		}
		if old, ok := byPath[p]; ok {
			if old.Kind != TreeDirectory {
				return nil, ErrInvalid
			}
			continue
		}
		byPath[p] = dir
		byID[dir.ID] = true
	}
	// Keep inferred folders only while they contain something. Explicit
	// directories remain even when empty, which is how personal drives retain
	// a user's intentionally created empty folders.
	for p, e := range byPath {
		if e.Kind != TreeDirectory || !e.Implicit {
			continue
		}
		hasDescendant := false
		for other := range byPath {
			if other != p && pathContains(p, other) {
				hasDescendant = true
				break
			}
		}
		if !hasDescendant {
			delete(byPath, p)
		}
	}
	out := make([]TreeEntry, 0, len(byPath))
	for _, e := range byPath {
		out = append(out, e)
	}
	sortTree(out)
	return out, nil
}

func addTreeEntries(current, additions []TreeEntry, destination string, replace bool, newID func() string, now time.Time) ([]TreeEntry, error) {
	out := cloneTree(current)
	validated := make([]TreeEntry, 0, len(additions))
	targetKinds := make(map[string]TreeEntry, len(additions))
	for _, raw := range additions {
		if raw.Kind != TreeFile && raw.Kind != TreeDirectory {
			return nil, ErrInvalid
		}
		rel := raw.Path
		if rel == "" {
			rel = raw.Name
		}
		if !validTreePath(rel) || raw.ID == "" || raw.Kind == TreeFile && raw.FileID == "" || raw.Kind == TreeDirectory && raw.FileID != "" {
			return nil, ErrInvalid
		}
		target := treeJoin(destination, rel)
		if !validTreePath(target) {
			return nil, ErrInvalid
		}
		if _, exists := targetKinds[target]; exists {
			return nil, ErrTreeCollision
		}
		copy := raw
		copy.Path = target
		copy.Name = path.Base(target)
		targetKinds[target] = copy
		validated = append(validated, copy)
	}
	// replace applies only to collisions with the prior snapshot. Do this
	// target-set pass before any mutation so a file from this same batch cannot
	// be removed when another entry needs it to become a parent directory.
	for _, target := range validated {
		for parent := treeParent(target.Path); parent != ""; parent = treeParent(parent) {
			if prior, exists := targetKinds[parent]; exists && prior.Kind != TreeDirectory {
				return nil, ErrTreeCollision
			}
		}
	}
	for _, raw := range validated {
		target := raw.Path
		copy := raw
		if copy.CreatedAt.IsZero() {
			copy.CreatedAt = now
		}
		// A batch receives fresh tree identities; immutable file objects keep
		// their UUID, while object creation happened before this transaction.
		copy.ID = newID()
		if copy.ID == "" {
			return nil, ErrInvalid
		}
		ancestors := []string{}
		for parent := treeParent(target); parent != ""; parent = treeParent(parent) {
			ancestors = append(ancestors, parent)
		}
		for i := len(ancestors) - 1; i >= 0; i-- {
			p := ancestors[i]
			idx := findTreePath(out, p)
			if idx >= 0 {
				if out[idx].Kind != TreeDirectory {
					if !replace {
						return nil, ErrTreeCollision
					}
					out = removePathTree(out, p)
					idx = -1
				}
				if idx >= 0 {
					continue
				}
			}
			id := newID()
			if id == "" {
				return nil, ErrInvalid
			}
			out = append(out, TreeEntry{ID: id, Path: p, Name: path.Base(p), Kind: TreeDirectory, CreatedAt: now, Implicit: true})
		}
		if idx := findTreePath(out, target); idx >= 0 {
			if !replace {
				return nil, ErrTreeCollision
			}
			out = removePathTree(out, target)
		}
		out = append(out, copy)
	}
	return out, nil
}

func mergeTreeTargets(current, targets []TreeEntry, replace bool) ([]TreeEntry, error) {
	// Replacement applies to conflicts with the existing snapshot, never to
	// malformed duplicate outputs within one operation.
	targetByPath := make(map[string]TreeEntry, len(targets))
	for _, target := range targets {
		if prior, exists := targetByPath[target.Path]; exists && prior.ID != target.ID {
			return nil, ErrTreeCollision
		}
		targetByPath[target.Path] = target
	}
	for _, target := range targets {
		if target.Kind != TreeFile {
			continue
		}
		for p, other := range targetByPath {
			if p != target.Path && pathContains(target.Path, p) && other.Kind != TreeFile {
				return nil, ErrTreeCollision
			}
		}
	}
	out := cloneTree(current)
	for _, target := range targets {
		if !validTreePath(target.Path) || !validTreeName(target.Name) || path.Base(target.Path) != target.Name {
			return nil, ErrInvalid
		}
		if idx := findTreePath(out, target.Path); idx >= 0 {
			if out[idx].ID == target.ID {
				out[idx] = target
				continue
			}
			if !replace {
				return nil, ErrTreeCollision
			}
			out = removePathTree(out, target.Path)
		}
		// A file cannot be an ancestor of another target/current entry.
		for _, existing := range out {
			if existing.Kind == TreeFile && pathContains(existing.Path, target.Path) {
				if !replace {
					return nil, ErrTreeCollision
				}
				out = removePathTree(out, existing.Path)
			}
		}
		out = append(out, target)
	}
	return out, nil
}

func selectedTreeRoots(entries []TreeEntry, ids []string) ([]TreeEntry, error) {
	if len(ids) == 0 {
		return nil, ErrInvalid
	}
	byID := make(map[string]TreeEntry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	selected := make([]TreeEntry, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" {
			return nil, ErrInvalid
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		e, ok := byID[id]
		if !ok {
			return nil, ErrNotFound
		}
		selected = append(selected, e)
	}
	sortTree(selected)
	roots := make([]TreeEntry, 0, len(selected))
	for _, candidate := range selected {
		covered := false
		for _, parent := range roots {
			if parent.Kind == TreeDirectory && pathContains(parent.Path, candidate.Path) {
				covered = true
				break
			}
		}
		if !covered {
			roots = append(roots, candidate)
		}
	}
	return roots, nil
}

func collectTreeSubtrees(entries, roots []TreeEntry) []TreeEntry {
	out := make([]TreeEntry, 0)
	for _, e := range entries {
		for _, root := range roots {
			if e.ID == root.ID || root.Kind == TreeDirectory && pathContains(root.Path, e.Path) {
				out = append(out, e)
				break
			}
		}
	}
	sortTree(out)
	return out
}

func subtreeFor(entries []TreeEntry, root TreeEntry) []TreeEntry {
	if root.Kind != TreeDirectory {
		return []TreeEntry{root}
	}
	out := make([]TreeEntry, 0)
	for _, e := range entries {
		if e.ID == root.ID || pathContains(root.Path, e.Path) {
			out = append(out, e)
		}
	}
	sortTree(out)
	return out
}

func removeTreeRoots(entries, roots []TreeEntry) []TreeEntry {
	out := make([]TreeEntry, 0, len(entries))
	for _, e := range entries {
		remove := false
		for _, root := range roots {
			if e.ID == root.ID || root.Kind == TreeDirectory && pathContains(root.Path, e.Path) {
				remove = true
				break
			}
		}
		if !remove {
			out = append(out, e)
		}
	}
	return out
}

func removePathTree(entries []TreeEntry, target string) []TreeEntry {
	out := make([]TreeEntry, 0, len(entries))
	for _, e := range entries {
		if e.Path != target && !pathContains(target, e.Path) {
			out = append(out, e)
		}
	}
	return out
}

func makeTreePlan(before, after []TreeEntry) TreePlan {
	oldByID, newByID := map[string]TreeEntry{}, map[string]TreeEntry{}
	for _, e := range before {
		oldByID[e.ID] = e
	}
	for _, e := range after {
		newByID[e.ID] = e
	}
	changes := make([]TreeChange, 0)
	for id, next := range newByID {
		old, exists := oldByID[id]
		if !exists {
			copy := next
			changes = append(changes, TreeChange{Kind: "add", After: &copy})
			continue
		}
		if old.Path == next.Path && old.FileID == next.FileID && old.Kind == next.Kind && old.Name == next.Name {
			continue
		}
		beforeCopy, afterCopy := old, next
		kind := "move"
		if old.FileID != next.FileID || old.Kind != next.Kind {
			kind = "replace"
		}
		changes = append(changes, TreeChange{Kind: kind, Before: &beforeCopy, After: &afterCopy})
	}
	for id, old := range oldByID {
		if _, exists := newByID[id]; exists {
			continue
		}
		copy := old
		changes = append(changes, TreeChange{Kind: "delete", Before: &copy})
	}
	sort.Slice(changes, func(i, j int) bool {
		a, b := "", ""
		if changes[i].After != nil {
			a = changes[i].After.Path
		} else if changes[i].Before != nil {
			a = changes[i].Before.Path
		}
		if changes[j].After != nil {
			b = changes[j].After.Path
		} else if changes[j].Before != nil {
			b = changes[j].Before.Path
		}
		return a < b
	})
	return TreePlan{Entries: cloneTree(after), Changes: changes}
}

func validTreePath(value string) bool {
	if value == "" || len(value) > 4096 || !utf8.ValidString(value) || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00\r\n") || path.Clean(value) != value {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if !validTreeName(segment) || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func validTreeDirectory(value string) bool { return value == "" || validTreePath(value) }

// ValidTreePathOrRoot validates one canonical drive-relative path; the empty
// string denotes the root directory.
func ValidTreePathOrRoot(value string) bool { return validTreeDirectory(value) }

// ValidTreeEntryPath validates a non-root entry path.
func ValidTreeEntryPath(value string) bool { return validTreePath(value) }

func validTreeName(value string) bool {
	return value != "" && len(value) <= 255 && utf8.ValidString(value) && strings.TrimSpace(value) != "" &&
		!strings.ContainsAny(value, "/\\\x00\r\n") && value != "." && value != ".."
}

func treeJoin(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func treeParent(value string) string {
	parent := path.Dir(value)
	if parent == "." {
		return ""
	}
	return parent
}

func pathContains(parent, child string) bool {
	return child == parent || strings.HasPrefix(child, parent+"/")
}

func findTreeID(entries []TreeEntry, id string) int {
	for i := range entries {
		if entries[i].ID == id {
			return i
		}
	}
	return -1
}

func findTreePath(entries []TreeEntry, p string) int {
	for i := range entries {
		if entries[i].Path == p {
			return i
		}
	}
	return -1
}

func isDirectoryPath(entries []TreeEntry, p string) bool {
	i := findTreePath(entries, p)
	return i >= 0 && entries[i].Kind == TreeDirectory
}

func sortTree(entries []TreeEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Path != entries[j].Path {
			return entries[i].Path < entries[j].Path
		}
		return entries[i].ID < entries[j].ID
	})
}

func cloneTree(entries []TreeEntry) []TreeEntry {
	return append([]TreeEntry(nil), entries...)
}
