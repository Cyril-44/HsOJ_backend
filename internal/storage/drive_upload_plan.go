package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"time"
)

// DriveUploadChoice is a user's resolution for one incoming upload index.
type DriveUploadChoice struct {
	Index        int    `json:"index"`
	Path         string `json:"path"`
	ExistingID   string `json:"existingId"`
	Action       string `json:"action"`
	ExistingName string `json:"existingName,omitempty"`
	IncomingName string `json:"incomingName,omitempty"`
}

type DriveUploadConflict struct {
	ChoiceIndex int                  `json:"choiceIndex"`
	Conflict    DriveUploadCollision `json:"conflict"`
}

type DriveUploadCollision struct {
	Index      int               `json:"index"`
	Existing   DriveUploadObject `json:"existing"`
	Incoming   DriveUploadObject `json:"incoming"`
	CanReplace bool              `json:"canReplace"`
}

type DriveUploadObject struct {
	ID   string        `json:"id,omitempty"`
	Path string        `json:"path"`
	Name string        `json:"name"`
	Kind TreeEntryKind `json:"kind"`
	Size int64         `json:"size"`
}

// planDriveUpload applies additions in order. A nil conflict means all
// collisions were explicitly resolved and the returned plan is safe to commit.
func planDriveUpload(current []TreeEntry, directory string, additions []TreeEntry, choices []DriveUploadChoice, newID func() string, now time.Time) (TreePlan, *DriveUploadConflict, error) {
	base, err := normalizeTree(current)
	if err != nil {
		return TreePlan{}, nil, err
	}
	if !validTreeDirectory(directory) {
		return TreePlan{}, nil, ErrInvalid
	}
	if directory != "" && !isDirectoryPath(base, directory) {
		return TreePlan{}, nil, ErrNotFound
	}
	if len(additions) == 0 || newID == nil {
		return TreePlan{}, nil, ErrInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	before := cloneTree(base)
	prepared := make([]TreeEntry, len(additions))
	for i, raw := range additions {
		if raw.Kind != TreeFile || raw.ID == "" || raw.FileID == "" {
			return TreePlan{}, nil, ErrInvalid
		}
		rel := raw.Path
		if rel == "" {
			rel = raw.Name
		}
		if !validTreePath(rel) {
			return TreePlan{}, nil, ErrInvalid
		}
		target := treeJoin(directory, rel)
		if !validTreePath(target) {
			return TreePlan{}, nil, ErrInvalid
		}
		prepared[i] = raw
		prepared[i].Path, prepared[i].Name = target, path.Base(target)
		if prepared[i].CreatedAt.IsZero() {
			prepared[i].CreatedAt = now
		}
	}
	choiceByIndex := make(map[int]DriveUploadChoice, len(choices))
	lastChoiceIndex := -1
	for _, c := range choices {
		if c.Index <= lastChoiceIndex || c.Index >= len(additions) || !validTreePath(c.Path) || c.ExistingID == "" {
			return TreePlan{}, nil, ErrInvalid
		}
		switch c.Action {
		case "replace", "discard":
			if c.ExistingName != "" || c.IncomingName != "" {
				return TreePlan{}, nil, ErrInvalid
			}
		case "rename":
			if !validTreeName(c.ExistingName) || !validTreeName(c.IncomingName) {
				return TreePlan{}, nil, ErrInvalid
			}
		default:
			return TreePlan{}, nil, ErrInvalid
		}
		choiceByIndex[c.Index] = c
		lastChoiceIndex = c.Index
	}
	choiceCount := 0
	for i, incoming := range prepared {
		target := incoming.Path
		blocker := uploadBlocker(base, target)
		choice, hasChoice := choiceByIndex[i]
		if blocker != nil {
			conflict := uploadCollision(i, *blocker, incoming)
			if blocker.Path != target {
				conflict.Incoming.Path, conflict.Incoming.Name, conflict.Incoming.Kind, conflict.Incoming.Size = blocker.Path, blocker.Name, TreeDirectory, 0
			}
			if !hasChoice || choice.Path != blocker.Path || choice.ExistingID != driveUploadVerifier(*blocker) {
				return TreePlan{}, &DriveUploadConflict{ChoiceIndex: choiceCount, Conflict: conflict}, nil
			}
			switch choice.Action {
			case "discard":
				choiceCount++
				continue
			case "replace":
				if blocker.Kind != TreeFile || blocker.Path != target {
					return TreePlan{}, nil, ErrTreeCollision
				}
				incoming.ID = blocker.ID
				base = removePathTree(base, blocker.Path)
			case "rename":
				oldPath := blocker.Path
				newOldPath := treeJoin(treeParent(oldPath), choice.ExistingName)
				newIncomingPath := treeJoin(treeParent(oldPath), choice.IncomingName)
				if !validTreePath(newIncomingPath) || newOldPath == newIncomingPath {
					return TreePlan{}, nil, ErrInvalid
				}
				if newOldPath != oldPath {
					if !validTreePath(newOldPath) {
						return TreePlan{}, nil, ErrInvalid
					}
					if findTreePath(base, newOldPath) >= 0 && !pathContains(oldPath, newOldPath) {
						return TreePlan{}, nil, ErrTreeCollision
					}
					base, err = relocateUploadSubtree(base, oldPath, newOldPath)
					if err != nil {
						return TreePlan{}, nil, err
					}
				}
				if blocker.Path != target && findTreePath(base, newIncomingPath) >= 0 {
					return TreePlan{}, nil, ErrTreeCollision
				}
				// Renaming a blocking ancestor preserves the incoming suffix.
				if blocker.Path != target {
					suffix := target[len(blocker.Path):]
					newIncomingPath += suffix
					if !validTreePath(newIncomingPath) {
						return TreePlan{}, nil, ErrInvalid
					}
				}
				incoming.Path, incoming.Name = newIncomingPath, path.Base(newIncomingPath)
				if findTreePath(base, incoming.Path) >= 0 {
					return TreePlan{}, nil, ErrTreeCollision
				}
			default:
				return TreePlan{}, nil, ErrInvalid
			}
			choiceCount++
		} else if hasChoice {
			choiceCount++
			if choice.Action == "discard" {
				continue
			}
		}
		for p := treeParent(incoming.Path); p != ""; p = treeParent(p) {
			if idx := findTreePath(base, p); idx >= 0 && base[idx].Kind != TreeDirectory {
				return TreePlan{}, nil, ErrTreeCollision
			}
			if findTreePath(base, p) < 0 {
				id := "dir:" + p
				base = append(base, TreeEntry{ID: id, Path: p, Name: path.Base(p), Kind: TreeDirectory, CreatedAt: now, Implicit: true})
			}
		}
		if findTreePath(base, incoming.Path) >= 0 {
			return TreePlan{}, nil, ErrTreeCollision
		}
		base = append(base, incoming)
	}
	base, err = normalizeTree(base)
	if err != nil {
		return TreePlan{}, nil, err
	}
	return makeTreePlan(before, base), nil, nil
}

func uploadBlocker(entries []TreeEntry, target string) *TreeEntry {
	if i := findTreePath(entries, target); i >= 0 {
		e := entries[i]
		return &e
	}
	for p := treeParent(target); p != ""; p = treeParent(p) {
		if i := findTreePath(entries, p); i >= 0 && entries[i].Kind != TreeDirectory {
			e := entries[i]
			return &e
		}
	}
	return nil
}

func uploadCollision(index int, existing, incoming TreeEntry) DriveUploadCollision {
	return DriveUploadCollision{Index: index, Existing: DriveUploadObject{ID: driveUploadVerifier(existing), Path: existing.Path, Name: existing.Name, Kind: existing.Kind, Size: existing.Size}, Incoming: DriveUploadObject{Path: incoming.Path, Name: incoming.Name, Kind: incoming.Kind, Size: incoming.Size}, CanReplace: existing.Kind == TreeFile && existing.Path == incoming.Path}
}

func driveUploadVerifier(entry TreeEntry) string {
	digest := sha256.Sum256([]byte(entry.ID + "\x00" + entry.FileID))
	return hex.EncodeToString(digest[:])
}

func relocateUploadSubtree(entries []TreeEntry, oldRoot, newRoot string) ([]TreeEntry, error) {
	for _, e := range entries {
		if e.Path != oldRoot && pathContains(oldRoot, e.Path) {
			rebased := newRoot + e.Path[len(oldRoot):]
			if findTreePath(entries, rebased) >= 0 && !pathContains(oldRoot, rebased) {
				return nil, ErrTreeCollision
			}
		}
	}
	for i := range entries {
		if entries[i].Path == oldRoot || pathContains(oldRoot, entries[i].Path) {
			entries[i].Path = newRoot + entries[i].Path[len(oldRoot):]
			entries[i].Name = path.Base(entries[i].Path)
			if entries[i].Implicit {
				entries[i].ID = "dir:" + entries[i].Path
			}
		}
	}
	return normalizeTree(entries)
}
