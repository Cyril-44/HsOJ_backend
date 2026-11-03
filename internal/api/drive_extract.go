package api

import (
	"errors"
	"mime"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/storage"
)

func (s *Server) driveExtract(w http.ResponseWriter, r *http.Request, owner uuid.UUID, displayName string, expected int64, operationID uuid.UUID, entryIDs []string, destinationPath, reason string, replace bool) {
	if len(entryIDs) == 0 || !storage.ValidTreePathOrRoot(destinationPath) {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	seenIDs := make(map[string]bool, len(entryIDs))
	for _, id := range entryIDs {
		if id == "" || seenIDs[id] {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		seenIDs[id] = true
	}
	selected, err := s.storageService.DriveSelection(r.Context(), owner, displayName, entryIDs)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	if len(selected) != len(entryIDs) {
		s.writeStorageError(w, r, storage.ErrInvalid)
		return
	}
	var sourceBytes int64
	for _, entry := range selected {
		if entry.Kind != storage.TreeFile {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		sourceBytes += entry.Size
		if sourceBytes > importMaxBytes {
			httpx.Fail(w, r, 413, "request_too_large", "selected archives exceed the 200 MiB input limit", map[string]any{"limit": importMaxBytes})
			return
		}
	}
	// Root folders and explicit empty archive directories are added before files
	// so the planner never mistakes a later explicit folder for a duplicate
	// inferred parent. Every byte is staged before the one tree transaction.
	directories := make(map[string]storage.TreeEntry)
	files := make([]storage.TreeEntry, 0)
	staged := make([]storage.FileRecord, 0)
	seenPaths := make(map[string]bool)
	budget := &archiveWalkBudget{}
	skipped := 0
	for _, source := range selected {
		record, err := s.storageService.PinnedRecord(r.Context(), source.FileID)
		if err != nil || record.OwnerID != owner || record.Category != storage.UserData || record.Size != source.Size {
			s.writeStorageError(w, r, storage.ErrNotFound)
			return
		}
		compressed, err := s.storageService.GetPinned(r.Context(), source.FileID)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		stem := path.Base(destinationDir(source.Path))
		if !validDriveInputPath(stem) {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		relRoot := stem
		if destinationPath == "" {
			parent := path.Dir(source.Path)
			if parent != "." {
				relRoot = path.Join(parent, stem)
			}
		}
		if !validDriveInputPath(relRoot) {
			s.writeStorageError(w, r, storage.ErrInvalid)
			return
		}
		if seenPaths[relRoot] {
			s.writeStorageError(w, r, storage.ErrTreeCollision)
			return
		}
		seenPaths[relRoot] = true
		directories[relRoot] = storage.TreeEntry{ID: uuid.NewString(), Path: relRoot, Name: path.Base(relRoot), Kind: storage.TreeDirectory, CreatedAt: time.Now().UTC()}
		walkSkipped, walkErr := walkArchiveWithBudget(source.Path, []byte(compressed), true, budget, func(entry archiveEntry) error {
			archivePath := entry.name
			if entry.directory {
				archivePath = strings.TrimSuffix(archivePath, "/")
			}
			if !validDriveInputPath(archivePath) {
				return storage.ErrInvalid
			}
			target := path.Join(relRoot, archivePath)
			if !validDriveInputPath(target) || seenPaths[target] {
				return storage.ErrInvalid
			}
			seenPaths[target] = true
			if entry.directory {
				directories[target] = storage.TreeEntry{ID: uuid.NewString(), Path: target, Name: path.Base(target), Kind: storage.TreeDirectory, CreatedAt: time.Now().UTC()}
				return nil
			}
			contentType := mime.TypeByExtension(strings.ToLower(path.Ext(target)))
			if parsed, _, parseErr := mime.ParseMediaType(contentType); parseErr == nil && parsed != "" {
				contentType = parsed
			} else {
				contentType = "application/octet-stream"
			}
			stored, err := s.storageService.PrepareUserData(r.Context(), owner, target, string(entry.content), contentType)
			if err != nil {
				return err
			}
			staged = append(staged, *stored)
			files = append(files, storage.TreeEntry{ID: stored.ID, Path: target, Name: path.Base(target), Kind: storage.TreeFile, FileID: stored.ID, Size: stored.Size, CreatedAt: stored.CreatedAt, ContentType: stored.ContentType, Checksum: stored.Checksum})
			return nil
		})
		if walkErr != nil {
			if errors.Is(walkErr, errArchiveLimit) {
				httpx.Fail(w, r, 413, "request_too_large", "archive exceeds extraction entry or byte limits", nil)
				return
			}
			if errors.Is(walkErr, storage.ErrInvalid) {
				s.writeStorageError(w, r, storage.ErrInvalid)
				return
			}
			if errors.Is(walkErr, errUnsupportedArchive) {
				httpx.Fail(w, r, 400, "unsupported_format", walkErr.Error(), nil)
				return
			}
			s.writeStorageError(w, r, walkErr)
			return
		}
		skipped += walkSkipped
	}
	additionList := make([]storage.TreeEntry, 0, len(directories)+len(files))
	for _, entry := range directories {
		additionList = append(additionList, entry)
	}
	sort.Slice(additionList, func(i, j int) bool {
		depthI, depthJ := strings.Count(additionList[i].Path, "/"), strings.Count(additionList[j].Path, "/")
		if depthI != depthJ {
			return depthI < depthJ
		}
		return additionList[i].Path < additionList[j].Path
	})
	additionList = append(additionList, files...)
	result, err := s.storageService.ApplyDriveOperation(r.Context(), owner, displayName, expected, operationID, "extract", reason, storage.TreeOperation{
		Action: "extract", DestinationPath: destinationPath, Replace: replace, Additions: additionList,
	}, staged)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"revision": result.Revision, "items": result.Items, "skipped": skipped})
}
