package drivetree

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/storage"
)

func TestBuildReplaysNodeVersionStreamWithoutIntermediateNodeHistory(t *testing.T) {
	owner, driveID, nodeID := uuid.New(), uuid.New(), uuid.New()
	v2, v3, otherNode := uuid.New(), uuid.New(), uuid.New()
	t1 := time.Date(2025, 4, 3, 10, 0, 0, 0, time.UTC)
	t2, t3, t4, t5 := t1.Add(time.Minute), t1.Add(2*time.Minute), t1.Add(3*time.Minute), t1.Add(4*time.Minute)
	deleted := t5
	node := func(fileID, name string, updated time.Time, deletedAt *time.Time) Node {
		return Node{ID: nodeID.String(), DriveID: driveID.String(), FileID: fileID, Name: name, UpdatedAt: updated, DeletedAt: deletedAt}
	}
	other := Node{ID: otherNode.String(), DriveID: driveID.String(), FileID: otherNode.String(), Name: "second.txt", UpdatedAt: t1}
	files := map[string]File{
		nodeID.String():    {ID: nodeID.String(), OwnerID: owner.String(), Category: "userdata", ObjectKey: nodeID.String(), Size: 4, ContentType: "text/plain", Checksum: "v1"},
		v2.String():        {ID: v2.String(), OwnerID: owner.String(), Category: "userdata", ObjectKey: v2.String(), Size: 5, ContentType: "text/plain", Checksum: "v2"},
		v3.String():        {ID: v3.String(), OwnerID: owner.String(), Category: "userdata", ObjectKey: v3.String(), Size: 6, ContentType: "text/plain", Checksum: "v3"},
		otherNode.String(): {ID: otherNode.String(), OwnerID: owner.String(), Category: "userdata", ObjectKey: otherNode.String(), Size: 3, ContentType: "text/plain", Checksum: "other"},
	}
	versions := []FileVersion{
		{ID: uuid.NewString(), FileID: nodeID.String(), RegistryFileID: nodeID.String(), VersionNo: 1, ObjectKey: nodeID.String(), Checksum: "v1", Size: 4, CreatedBy: owner.String(), CreatedAt: t1},
		{ID: uuid.NewString(), FileID: nodeID.String(), RegistryFileID: v2.String(), VersionNo: 2, ObjectKey: v2.String(), Checksum: "v2", Size: 5, CreatedBy: owner.String(), CreatedAt: t2},
		{ID: uuid.NewString(), FileID: nodeID.String(), RegistryFileID: v3.String(), VersionNo: 3, ObjectKey: v3.String(), Checksum: "v3", Size: 6, CreatedBy: owner.String(), CreatedAt: t3},
		{ID: uuid.NewString(), FileID: otherNode.String(), RegistryFileID: otherNode.String(), VersionNo: 1, ObjectKey: otherNode.String(), Checksum: "other", Size: 3, CreatedBy: owner.String(), CreatedAt: t1},
	}
	current := []Node{node(v3.String(), "nested/renamed.txt", t5, &deleted), func() Node { n := other; n.DeletedAt = &deleted; n.UpdatedAt = t5; return n }()}
	events := []NodeEvent{
		{Revision: 1, OccurredAt: t1, Node: node(nodeID.String(), "nested/input.txt", t1, nil)},
		{Revision: 2, OccurredAt: t1, Node: other},
		// The intermediate versions have no matching node_history rows.
		{Revision: 3, OccurredAt: t4, Node: node(v3.String(), "nested/renamed.txt", t4, nil)},
		{Revision: 4, OccurredAt: t5, Node: node(v3.String(), "nested/renamed.txt", t5, &deleted)},
		{Revision: 5, OccurredAt: t5, Node: func() Node { n := other; n.DeletedAt = &deleted; n.UpdatedAt = t5; return n }()},
	}
	drive := Drive{ID: driveID.String(), OwnerID: owner.String(), CreatedAt: t1.Add(-time.Hour)}
	actors := map[string]bool{owner.String(): true}
	first, err := Build(drive, current, events, versions, files, actors)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Build(drive, current, events, versions, files, actors)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Snapshots) != 5 || first.CurrentFiles != 0 {
		t.Fatalf("unexpected replay length/current state: %#v", first)
	}
	if first.Snapshots[0].Action != "upload" || first.Snapshots[0].FileCount != 2 || first.Snapshots[0].Revision != 1 {
		t.Fatalf("first whole-drive baseline is incorrect: %#v", first.Snapshots[0])
	}
	directory := first.Snapshots[0].Entries[0]
	if directory.Kind != storage.TreeDirectory || directory.Implicit {
		t.Fatalf("legacy directory was not materialized as a persistent tree entry: %#v", directory)
	}
	if _, err := uuid.Parse(directory.ID); err != nil || directory.ID != second.Snapshots[0].Entries[0].ID {
		t.Fatalf("directory identity is not a stable UUID: %q", directory.ID)
	}
	assertNodeObject := func(revision int, want string) {
		t.Helper()
		for _, entry := range first.Snapshots[revision].Entries {
			if entry.ID == nodeID.String() && entry.Kind == storage.TreeFile {
				if entry.FileID != want {
					t.Fatalf("revision %d points at %s; want %s", revision+1, entry.FileID, want)
				}
				return
			}
		}
		t.Fatalf("revision %d lost stable node identity %s", revision+1, nodeID)
	}
	assertNodeObject(0, nodeID.String())
	assertNodeObject(1, v2.String())
	assertNodeObject(2, v3.String())
	if first.Snapshots[3].FileCount != 2 || first.Snapshots[4].FileCount != 0 || first.Snapshots[4].Action != "delete" {
		t.Fatalf("rename or batch deletion state is wrong: %#v", first.Snapshots[3:])
	}
	for i := range first.Snapshots {
		if first.Snapshots[i].OperationID != second.Snapshots[i].OperationID || first.Snapshots[i].RequestHash != second.Snapshots[i].RequestHash {
			t.Fatal("operation fingerprints are not deterministic")
		}
	}
}

func TestBuildRejectsForeignHistoricalObjectAndStaleCurrentNode(t *testing.T) {
	owner, other, driveID, nodeID, objectID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	node := Node{ID: nodeID.String(), DriveID: driveID.String(), FileID: nodeID.String(), Name: "x", UpdatedAt: at}
	drive := Drive{ID: driveID.String(), OwnerID: owner.String(), CreatedAt: at.Add(-time.Hour)}
	files := map[string]File{
		nodeID.String():   {ID: nodeID.String(), OwnerID: owner.String(), Category: "userdata", ObjectKey: nodeID.String()},
		objectID.String(): {ID: objectID.String(), OwnerID: other.String(), Category: "userdata", ObjectKey: objectID.String()},
	}
	actors := map[string]bool{owner.String(): true, other.String(): true}
	versions := []FileVersion{{ID: uuid.NewString(), FileID: nodeID.String(), RegistryFileID: objectID.String(), VersionNo: 1, ObjectKey: objectID.String(), CreatedAt: at}}
	events := []NodeEvent{{Revision: 1, OccurredAt: at, Node: node}}
	if _, err := Build(drive, []Node{node}, events, versions, files, actors); !errors.Is(err, ErrInvalidLegacyTree) {
		t.Fatalf("foreign historical file object accepted: %v", err)
	}
	files[objectID.String()] = File{ID: objectID.String(), OwnerID: owner.String(), Category: "userdata", ObjectKey: objectID.String()}
	stale := node
	stale.Name = "changed-after-history.txt"
	if _, err := Build(drive, []Node{stale}, events, versions, files, actors); !errors.Is(err, ErrInvalidLegacyTree) {
		t.Fatalf("current row diverging from latest history accepted: %v", err)
	}
	files[nodeID.String()] = File{ID: nodeID.String(), OwnerID: owner.String(), Category: "userdata", ObjectKey: nodeID.String(), Deleted: true}
	if _, err := Build(drive, []Node{node}, events, nil, files, actors); !errors.Is(err, ErrInvalidLegacyTree) {
		t.Fatalf("active node with registry-hidden current object accepted: %v", err)
	}
}
