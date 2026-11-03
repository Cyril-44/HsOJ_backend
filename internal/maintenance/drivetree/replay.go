// Package drivetree contains pure replay logic for the one-shot legacy drive
// conversion. It is deliberately separate from runtime storage services.
package drivetree

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/storage"
)

const ConversionReason = "legacy drive history conversion"

var ErrInvalidLegacyTree = errors.New("invalid legacy drive history")

type Drive struct {
	ID, OwnerID       string
	CreatedAt         time.Time
	RevisionNo        int64
	TreeFormatVersion int16
}

type Node struct {
	ID, DriveID, FileID, Name string
	DeletedAt                 *time.Time
	UpdatedAt                 time.Time
}

type NodeEvent struct {
	Revision   int64
	OccurredAt time.Time
	Node       Node
}

type File struct {
	ID, OwnerID, Category, ObjectKey, ContentType, Checksum, CreatedBy string
	Size                                                               int64
	CreatedAt                                                          time.Time
	Deleted                                                            bool
}

type FileVersion struct {
	ID, FileID, RegistryFileID, ObjectKey, Checksum, CreatedBy string
	VersionNo                                                  int
	Size                                                       int64
	CreatedAt                                                  time.Time
}

type Snapshot struct {
	Revision    int64
	OperationID uuid.UUID
	Action      string
	ActorID     uuid.UUID
	At          time.Time
	RequestHash string
	FileCount   int
	Changes     []storage.TreeChange
	Entries     []storage.TreeEntry
}

type Report struct {
	DriveID        string     `json:"driveId"`
	OwnerID        string     `json:"ownerId"`
	Snapshots      []Snapshot `json:"snapshots"`
	CurrentFiles   int        `json:"currentFiles"`
	UnmatchedVers  int        `json:"unmatchedVersions"`
	DeletedFileIDs []string   `json:"-"`
}

// Build replays node and immutable file-version evidence into complete
// whole-drive snapshots. CurrentNodes must exactly match the latest stored
// node_history row for each node, so incomplete legacy evidence fails closed.
func Build(drive Drive, currentNodes []Node, nodeEvents []NodeEvent, versions []FileVersion, files map[string]File, validActors map[string]bool) (Report, error) {
	driveID, err := canonicalUUID(drive.ID)
	if err != nil {
		return Report{}, invalid("drive id")
	}
	ownerID, err := canonicalUUID(drive.OwnerID)
	if err != nil || !validActors[ownerID] {
		return Report{}, invalid("drive owner")
	}
	if drive.CreatedAt.IsZero() || drive.RevisionNo < 0 || drive.TreeFormatVersion < 0 || drive.TreeFormatVersion > 1 {
		return Report{}, invalid("drive metadata")
	}
	if drive.TreeFormatVersion == 1 || drive.RevisionNo != 0 {
		return Report{}, invalid("drive is already canonical or has an unexpected head")
	}

	latestEvent := map[string]NodeEvent{}
	firstAt := map[string]time.Time{}
	nodesAt := map[int64][]NodeEvent{}
	timesSet := map[int64]bool{}
	nodeIDs := map[string]bool{}
	for _, event := range nodeEvents {
		event.Node.ID, err = canonicalUUID(event.Node.ID)
		if err != nil || event.Revision < 1 || event.OccurredAt.IsZero() {
			return Report{}, invalid("node history identity or timestamp")
		}
		event.Node.DriveID, err = canonicalUUID(event.Node.DriveID)
		if err != nil || event.Node.DriveID != driveID || event.Node.Name == "" || event.Node.UpdatedAt.IsZero() {
			return Report{}, invalid("node history drive or path")
		}
		event.Node.FileID, err = canonicalUUID(event.Node.FileID)
		if err != nil {
			return Report{}, invalid("node history file id")
		}
		if !validLegacyPath(event.Node.Name) {
			return Report{}, invalid("unsafe or noncanonical historical path")
		}
		nodesAt[event.OccurredAt.UTC().UnixMicro()] = append(nodesAt[event.OccurredAt.UTC().UnixMicro()], event)
		timesSet[event.OccurredAt.UTC().UnixMicro()] = true
		if at, ok := firstAt[event.Node.ID]; !ok || event.OccurredAt.Before(at) {
			firstAt[event.Node.ID] = event.OccurredAt
		}
		if old, ok := latestEvent[event.Node.ID]; !ok || nodeEventLess(old, event) {
			latestEvent[event.Node.ID] = event
		}
		nodeIDs[event.Node.ID] = true
	}

	currentByID := map[string]Node{}
	for _, node := range currentNodes {
		node.ID, err = canonicalUUID(node.ID)
		if err != nil {
			return Report{}, invalid("current node id")
		}
		node.DriveID, err = canonicalUUID(node.DriveID)
		if err != nil || node.DriveID != driveID {
			return Report{}, invalid("current node drive")
		}
		node.FileID, err = canonicalUUID(node.FileID)
		if err != nil {
			return Report{}, invalid("current node file id")
		}
		if _, duplicate := currentByID[node.ID]; duplicate {
			return Report{}, invalid("duplicate current node")
		}
		currentByID[node.ID] = node
		event, ok := latestEvent[node.ID]
		if !ok || !sameNode(event.Node, node) {
			return Report{}, invalid("current drive node does not match its latest history row")
		}
	}
	if len(currentByID) != len(latestEvent) {
		return Report{}, invalid("node history contains an absent current node")
	}
	if len(nodeEvents) == 0 && len(currentNodes) != 0 {
		return Report{}, invalid("drive nodes have no node history")
	}
	for _, event := range nodeEvents {
		if err := validateOwnedFile(files[event.Node.FileID], event.Node.FileID, ownerID); err != nil {
			return Report{}, err
		}
	}

	versionsAt := map[int64][]FileVersion{}
	versionNumbers := map[string][]int{}
	matchedVersions := 0
	for _, version := range versions {
		logicalID, parseErr := canonicalUUID(version.FileID)
		if parseErr != nil {
			continue // unrelated categories and malformed unassociated rows remain evidence
		}
		if _, matched := nodeIDs[logicalID]; !matched {
			continue
		}
		matchedVersions++
		version.ID, err = canonicalUUID(version.ID)
		if err != nil || version.VersionNo < 1 || version.CreatedAt.IsZero() || version.Size < 0 {
			return Report{}, invalid("file version metadata")
		}
		version.FileID = logicalID
		version.RegistryFileID, err = canonicalUUID(version.RegistryFileID)
		if err != nil {
			return Report{}, invalid("file version registry id")
		}
		object := files[version.RegistryFileID]
		if err := validateOwnedFile(object, version.RegistryFileID, ownerID); err != nil {
			return Report{}, err
		}
		if version.ObjectKey != object.ObjectKey || version.ObjectKey != version.RegistryFileID || version.Size != object.Size || version.Checksum != object.Checksum {
			return Report{}, invalid("file version object reference, checksum, or size mismatch")
		}
		if version.CreatedBy != "" {
			version.CreatedBy, err = canonicalUUID(version.CreatedBy)
			if err != nil || !validActors[version.CreatedBy] {
				return Report{}, invalid("file version actor")
			}
		}
		timestamp := version.CreatedAt.UTC().UnixMicro()
		versionsAt[timestamp] = append(versionsAt[timestamp], version)
		versionNumbers[logicalID] = append(versionNumbers[logicalID], version.VersionNo)
		timesSet[timestamp] = true
	}
	for nodeID, numbers := range versionNumbers {
		sort.Ints(numbers)
		for index, versionNo := range numbers {
			if versionNo != index+1 {
				return Report{}, invalid(fmt.Sprintf("node %s has a gap in immutable file versions", nodeID))
			}
		}
	}
	times := make([]int64, 0, len(timesSet))
	for value := range timesSet {
		times = append(times, value)
	}
	if len(times) == 0 {
		times = append(times, drive.CreatedAt.UTC().UnixMicro())
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })

	activeNodes := map[string]Node{}
	currentVersions := map[string]FileVersion{}
	var previous []storage.TreeEntry
	snapshots := make([]Snapshot, 0, len(times))
	for index, timestamp := range times {
		groupedNodes := nodesAt[timestamp]
		sort.Slice(groupedNodes, func(i, j int) bool { return groupedNodes[i].Revision < groupedNodes[j].Revision })
		for _, event := range groupedNodes {
			activeNodes[event.Node.ID] = event.Node
		}
		groupedVersions := versionsAt[timestamp]
		sort.Slice(groupedVersions, func(i, j int) bool {
			if groupedVersions[i].FileID != groupedVersions[j].FileID {
				return groupedVersions[i].FileID < groupedVersions[j].FileID
			}
			return groupedVersions[i].VersionNo < groupedVersions[j].VersionNo
		})
		for _, version := range groupedVersions {
			currentVersions[version.FileID] = version
		}
		at := time.UnixMicro(timestamp).UTC()
		entries, err := snapshotEntries(activeNodes, currentVersions, files, firstAt)
		if err != nil {
			return Report{}, err
		}
		entries, err = persistentDirectories(driveID, entries)
		if err != nil {
			return Report{}, err
		}
		if _, err := storage.ListTreeEntries(entries, "", ""); err != nil {
			return Report{}, invalid("tree path collision or invalid path")
		}
		changes := treeChanges(previous, entries)
		action := "upload"
		if index > 0 {
			action = inferAction(changes)
		}
		actor, err := actorForGroup(groupedVersions, ownerID, validActors)
		if err != nil {
			return Report{}, err
		}
		hash, operationID, err := fingerprint(driveID, int64(index+1), entries)
		if err != nil {
			return Report{}, err
		}
		snapshots = append(snapshots, Snapshot{Revision: int64(index + 1), OperationID: operationID, Action: action, ActorID: actor, At: at, RequestHash: hash, FileCount: fileCountOf(entries), Changes: changes, Entries: entries})
		previous = entries
	}
	for nodeID, node := range currentByID {
		if version, ok := currentVersions[nodeID]; ok && version.RegistryFileID != node.FileID {
			return Report{}, invalid("latest file version does not match current drive node")
		}
		if files[node.FileID].Deleted && node.DeletedAt == nil {
			return Report{}, invalid("current active node references a registry-hidden object")
		}
	}
	deletedFiles := []string{}
	for id, file := range files {
		if file.Deleted && file.OwnerID == ownerID && file.Category == "userdata" {
			deletedFiles = append(deletedFiles, id)
		}
	}
	sort.Strings(deletedFiles)
	return Report{DriveID: driveID, OwnerID: ownerID, Snapshots: snapshots, CurrentFiles: fileCountOf(previous), UnmatchedVers: len(versions) - matchedVersions, DeletedFileIDs: deletedFiles}, nil
}

func persistentDirectories(driveID string, entries []storage.TreeEntry) ([]storage.TreeEntry, error) {
	namespace, err := uuid.Parse(driveID)
	if err != nil {
		return nil, invalid("drive id")
	}
	out := append([]storage.TreeEntry(nil), entries...)
	seen := map[string]bool{}
	for i := range out {
		if out[i].Kind == storage.TreeDirectory {
			id := uuid.NewSHA1(namespace, []byte("legacy-drive-directory:"+out[i].Path)).String()
			out[i].ID = id
			out[i].Implicit = false
		}
		if seen[out[i].ID] {
			return nil, invalid("duplicate stable tree identity")
		}
		seen[out[i].ID] = true
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func snapshotEntries(nodes map[string]Node, currentVersions map[string]FileVersion, files map[string]File, firstAt map[string]time.Time) ([]storage.TreeEntry, error) {
	byPath := map[string]storage.TreeEntry{}
	for nodeID, node := range nodes {
		if node.DeletedAt != nil {
			continue
		}
		logical, ok := files[node.FileID]
		if !ok || logical.Category != "userdata" {
			return nil, invalid("node references a non-personal file")
		}
		objectID, size, checksum := node.FileID, logical.Size, logical.Checksum
		if version, exists := currentVersions[nodeID]; exists {
			objectID, size, checksum = version.RegistryFileID, version.Size, version.Checksum
		}
		object, ok := files[objectID]
		if !ok {
			return nil, invalid("node version references a missing registry file")
		}
		createdAt := firstAt[nodeID]
		if createdAt.IsZero() {
			createdAt = node.UpdatedAt
		}
		pathName := node.Name
		if strings.TrimSpace(pathName) != pathName || !validLegacyPath(pathName) {
			return nil, invalid("unsafe or noncanonical legacy path")
		}
		fileEntry := storage.TreeEntry{ID: nodeID, Path: pathName, Name: path.Base(pathName), Kind: storage.TreeFile, FileID: objectID, Size: size, CreatedAt: createdAt.UTC(), ContentType: object.ContentType, Checksum: checksum}
		if old, exists := byPath[pathName]; exists && old.ID != fileEntry.ID {
			return nil, invalid("duplicate legacy path")
		}
		byPath[pathName] = fileEntry
		for parent := path.Dir(pathName); parent != "." && parent != ""; parent = path.Dir(parent) {
			dir := storage.TreeEntry{ID: "dir:" + parent, Path: parent, Name: path.Base(parent), Kind: storage.TreeDirectory, CreatedAt: createdAt.UTC(), Implicit: true}
			if old, exists := byPath[parent]; exists {
				if old.Kind != storage.TreeDirectory {
					return nil, invalid("file blocks a legacy directory path")
				}
				if dir.CreatedAt.Before(old.CreatedAt) {
					old.CreatedAt = dir.CreatedAt
					byPath[parent] = old
				}
			} else {
				byPath[parent] = dir
			}
		}
	}
	entries := make([]storage.TreeEntry, 0, len(byPath))
	for _, entry := range byPath {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, nil
}

func treeChanges(before, after []storage.TreeEntry) []storage.TreeChange {
	oldByID, newByID := map[string]storage.TreeEntry{}, map[string]storage.TreeEntry{}
	for _, entry := range before {
		oldByID[entry.ID] = entry
	}
	for _, entry := range after {
		newByID[entry.ID] = entry
	}
	changes := []storage.TreeChange{}
	for id, next := range newByID {
		old, exists := oldByID[id]
		if !exists {
			copy := next
			changes = append(changes, storage.TreeChange{Kind: "add", After: &copy})
			continue
		}
		if old.Path == next.Path && old.FileID == next.FileID && old.Size == next.Size && old.Checksum == next.Checksum && old.ContentType == next.ContentType && old.Name == next.Name {
			continue
		}
		beforeCopy, afterCopy := old, next
		kind := "move"
		if old.FileID != next.FileID {
			kind = "replace"
		}
		changes = append(changes, storage.TreeChange{Kind: kind, Before: &beforeCopy, After: &afterCopy})
	}
	for id, old := range oldByID {
		if _, exists := newByID[id]; !exists {
			copy := old
			changes = append(changes, storage.TreeChange{Kind: "delete", Before: &copy})
		}
	}
	sort.Slice(changes, func(i, j int) bool {
		key := func(change storage.TreeChange) string {
			if change.After != nil {
				return change.After.Path
			}
			if change.Before != nil {
				return change.Before.Path
			}
			return ""
		}
		return key(changes[i]) < key(changes[j])
	})
	return changes
}

func inferAction(changes []storage.TreeChange) string {
	if len(changes) == 0 {
		return "upload"
	}
	allDeletes, allMoves := true, true
	for _, change := range changes {
		allDeletes = allDeletes && change.Kind == "delete"
		allMoves = allMoves && change.Kind == "move"
	}
	if allDeletes {
		return "delete"
	}
	if allMoves {
		return "rename"
	}
	return "upload"
}

func actorForGroup(versions []FileVersion, owner string, validActors map[string]bool) (uuid.UUID, error) {
	actor := ""
	for _, version := range versions {
		if version.CreatedBy == "" {
			continue
		}
		if actor != "" && actor != version.CreatedBy {
			return uuid.Nil, invalid("multiple actors share one legacy transaction timestamp")
		}
		actor = version.CreatedBy
	}
	if actor == "" {
		actor = owner
	}
	if !validActors[actor] {
		return uuid.Nil, invalid("unresolved operation actor")
	}
	return uuid.Parse(actor)
}

func fingerprint(driveID string, revision int64, entries []storage.TreeEntry) (string, uuid.UUID, error) {
	type canonicalEntry struct {
		ID, Path, Name, Kind, FileID string
		Size                         int64
		CreatedAt                    time.Time
		ContentType, Checksum        string
		Implicit                     bool
	}
	canonical := make([]canonicalEntry, len(entries))
	for i, entry := range entries {
		canonical[i] = canonicalEntry{entry.ID, entry.Path, entry.Name, string(entry.Kind), entry.FileID, entry.Size, entry.CreatedAt.UTC().Truncate(time.Microsecond), entry.ContentType, entry.Checksum, entry.Implicit}
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", uuid.Nil, err
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", driveID, revision, raw)))
	hash := hex.EncodeToString(digest[:])
	namespace, err := uuid.Parse(driveID)
	if err != nil {
		return "", uuid.Nil, invalid("drive id")
	}
	operation := uuid.NewSHA1(namespace, []byte(fmt.Sprintf("legacy-drive-tree:%d:%s", revision, hash)))
	return hash, operation, nil
}

func validateOwnedFile(file File, id, owner string) error {
	if file.ID == "" || file.ID != id || file.OwnerID != owner || file.Category != "userdata" || file.ObjectKey != id || file.Size < 0 {
		return invalid("file object is missing, foreign, or not a personal drive object")
	}
	return nil
}

func validLegacyPath(value string) bool {
	if value == "" || len(value) > 4096 || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\\\x00\r\n") || strings.HasPrefix(value, "/") || path.Clean(value) != value {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || len(part) > 255 {
			return false
		}
	}
	return true
}

func nodeEventLess(a, b NodeEvent) bool {
	if !a.OccurredAt.Equal(b.OccurredAt) {
		return a.OccurredAt.Before(b.OccurredAt)
	}
	return a.Revision < b.Revision
}

func sameNode(a, b Node) bool {
	if a.ID != b.ID || a.DriveID != b.DriveID || a.FileID != b.FileID || a.Name != b.Name || !a.UpdatedAt.Equal(b.UpdatedAt) {
		return false
	}
	if a.DeletedAt == nil || b.DeletedAt == nil {
		return a.DeletedAt == nil && b.DeletedAt == nil
	}
	return a.DeletedAt.Equal(*b.DeletedAt)
}

func canonicalUUID(value string) (string, error) {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil {
		return "", fmt.Errorf("invalid UUID %q", value)
	}
	return id.String(), nil
}

func invalid(reason string) error { return fmt.Errorf("%w: %s", ErrInvalidLegacyTree, reason) }

func fileCountOf(entries []storage.TreeEntry) int {
	count := 0
	for _, entry := range entries {
		if entry.Kind == storage.TreeFile {
			count++
		}
	}
	return count
}
