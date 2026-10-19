// Package storage owns binary content: objects live in MinIO (bucket
// hsoj-files) and the database keeps only the file uuid registry plus the
// cloud-drive tree with immutable per-file version history.  When MinIO or
// the database are unavailable the service degrades to an in-memory
// registry so development and tests keep working; production attaches both.
package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const DefaultBucket = "hsoj-files"

type Category string

const (
	TestData    Category = "testdata"
	UserData    Category = "userdata"
	Assets      Category = "assets"
	ProblemFile Category = "problem_file"
)

var (
	ErrNotFound  = errors.New("file not found")
	ErrForbidden = errors.New("permission denied")
	ErrInvalid   = errors.New("invalid storage request")
)

// FileRecord is the registry entry for one stored object version.
type FileRecord struct {
	ID          string    `json:"id"`
	Category    Category  `json:"category"`
	OwnerID     uuid.UUID `json:"ownerId"`
	ProblemSlug string    `json:"problemSlug,omitempty"`
	// Name is the original filename (problem file space / imports); the
	// DB registry stores it in the path column.  Path mirrors Name for
	// problem-file records so API consumers read one field regardless of
	// category semantics (LOJ-style relative path).
	Name        string    `json:"name,omitempty"`
	Path        string    `json:"path,omitempty"`
	ObjectKey   string    `json:"objectKey"`
	ContentType string    `json:"contentType"`
	Checksum    string    `json:"checksum"`
	Size        int64     `json:"size"`
	Deleted     bool      `json:"deleted,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	content     string    // in-memory fallback content (no MinIO attached)
}

// Drive is a user's personal cloud drive.
type Drive struct {
	ID        string    `json:"id"`
	OwnerID   string    `json:"ownerId"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

// DriveNode is one file entry inside a drive (versions carry history).
type DriveNode struct {
	ID        string     `json:"id"`
	DriveID   string     `json:"driveId"`
	Name      string     `json:"name"`
	FileID    string     `json:"fileId"`
	Version   int        `json:"version"`
	Size      int64      `json:"size"`
	DeletedAt *time.Time `json:"deletedAt,omitempty"`
	UpdatedAt time.Time  `json:"updatedAt"`
}

// Version is one immutable version of a drive file.
type Version struct {
	VersionNo int       `json:"versionNo"`
	FileID    string    `json:"fileId"`
	Size      int64     `json:"size"`
	Checksum  string    `json:"checksum"`
	CreatedAt time.Time `json:"createdAt"`
}

type Service struct {
	mu sync.RWMutex

	client *minio.Client
	bucket string
	db     *sql.DB
	// durableFallback keeps registry rows when no database is attached.
	durableFallback bool

	files       map[string]*FileRecord
	drives      map[string]*Drive
	nodes       map[string]*DriveNode // nodeID -> node
	byDrive     map[string][]string   // driveID -> nodeIDs (insertion order)
	ownerDrives map[string]string     // ownerID -> driveID
	versions    map[string][]Version  // fileID -> versions
}

// New builds the storage service.  endpoint/access/secret may be empty for
// an in-memory fallback; db may be nil likewise.
func New(endpoint, accessKey, secretKey, bucket string, useSSL bool, db *sql.DB) (*Service, error) {
	if (endpoint != "" || accessKey != "" || secretKey != "") && (endpoint == "" || accessKey == "" || secretKey == "") {
		return nil, fmt.Errorf("MinIO requires MINIO_ENDPOINT, MINIO_ACCESS_KEY and MINIO_SECRET_KEY together; leave all three empty for memory-only file storage")
	}
	s := &Service{
		bucket: bucket, db: db,
		files: map[string]*FileRecord{}, drives: map[string]*Drive{},
		nodes: map[string]*DriveNode{}, byDrive: map[string][]string{},
		ownerDrives: map[string]string{}, versions: map[string][]Version{},
		durableFallback: db == nil,
	}
	if s.bucket == "" {
		s.bucket = DefaultBucket
	}
	if endpoint != "" && accessKey != "" {
		client, err := minio.New(endpoint, &minio.Options{
			Creds: credentials.NewStaticV4(accessKey, secretKey, ""), Secure: useSSL,
		})
		if err != nil {
			return nil, err
		}
		s.client = client
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		exists, err := client.BucketExists(ctx, s.bucket)
		if err != nil {
			return nil, fmt.Errorf("minio bucket check: %w", err)
		}
		if !exists {
			if err := client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{}); err != nil {
				return nil, fmt.Errorf("minio make bucket: %w", err)
			}
		}
	}
	if db != nil {
		var ready bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM storage.files)`).Scan(&ready); err != nil {
			return nil, fmt.Errorf("initialize file registry: %w", err)
		}
	}
	return s, nil
}

// Put stores content and returns the registry record.  With MinIO attached
// the bytes go to the object store; otherwise they ride in the record
// (fallback mode only).
func (s *Service) Put(ctx context.Context, category Category, ownerID uuid.UUID, problemSlug, content, contentType string) (*FileRecord, error) {
	return s.PutNamed(ctx, category, ownerID, problemSlug, "", content, contentType)
}

// PutNamed stores a file carrying its original filename (problem file
// space).  The name lives in the registry path column and FileRecord.Name.
func (s *Service) PutNamed(ctx context.Context, category Category, ownerID uuid.UUID, problemSlug, name, content, contentType string) (*FileRecord, error) {
	// Empty content is legal (zero-byte testdata files); only the category
	// and ownership invariants are enforced here.
	if category != TestData && category != UserData && category != Assets && category != ProblemFile ||
		ownerID == uuid.Nil || (category == TestData && problemSlug == "") || (category == ProblemFile && (problemSlug == "" || name == "")) {
		return nil, ErrInvalid
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	sum := sha256.Sum256([]byte(content))
	fileID := uuid.NewString()
	key := fileID
	if s.client != nil {
		_, err := s.client.PutObject(ctx, s.bucket, key, strings.NewReader(content), int64(len(content)),
			minio.PutObjectOptions{ContentType: contentType})
		if err != nil {
			return nil, err
		}
	}
	registryPath := ""
	if category == ProblemFile {
		registryPath = name
	}
	record := &FileRecord{
		ID: fileID, ObjectKey: key, ContentType: contentType, Category: category, OwnerID: ownerID, ProblemSlug: problemSlug,
		Name: name, Checksum: hex.EncodeToString(sum[:]), Size: int64(len(content)),
		CreatedAt: time.Now().UTC(),
	}
	if category == ProblemFile {
		record.Path = name
	}
	if s.client == nil {
		record.content = content
	}
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `
			INSERT INTO storage.files (id, path, object_key,
			                           content_type, size_bytes, checksum_sha256, created_by, updated_at, category, owner_id, problem_slug)
            VALUES ($1, $2, $3, $4, $5, $6, $7, now(), $8, $7, $9)`,
			fileID, registryPath, key, contentType, record.Size, record.Checksum, ownerID, category, problemSlug)
		if err != nil {
			return nil, err
		}
	}
	if s.db == nil {
		s.mu.Lock()
		s.files[fileID] = record
		s.mu.Unlock()
	}
	return record, nil
}

// Get returns the full content of one file by id.
func (s *Service) Get(ctx context.Context, fileID string) (string, error) {
	record, err := s.Record(fileID)
	if err != nil {
		return "", err
	}
	return s.readObject(ctx, record)
}

func (s *Service) readObject(ctx context.Context, record FileRecord) (string, error) {
	if s.client == nil {
		return record.content, nil
	}
	object, err := s.client.GetObject(ctx, s.bucket, record.ObjectKey, minio.GetObjectOptions{})
	if err != nil {
		return "", err
	}
	defer object.Close()
	raw, err := io.ReadAll(io.LimitReader(object, record.Size+1))
	if err != nil {
		return "", err
	}
	if int64(len(raw)) != record.Size {
		return "", fmt.Errorf("object size mismatch")
	}
	sum := sha256.Sum256(raw)
	if record.Checksum != "" && hex.EncodeToString(sum[:]) != record.Checksum {
		return "", fmt.Errorf("object checksum mismatch")
	}
	return string(raw), nil
}

// SoftDelete hides a file while keeping registry + object history.
func (s *Service) SoftDelete(ctx context.Context, fileID string) error {
	if s.db != nil {
		result, err := s.db.ExecContext(ctx, `UPDATE storage.files SET deleted_at=now(),updated_at=now() WHERE id=$1 AND deleted_at IS NULL`, fileID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n == 0 {
			return ErrNotFound
		}
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[fileID]
	if f == nil {
		return ErrNotFound
	}
	f.Deleted = true
	return nil
}

// ---------------------------------------------------------------------------
// Cloud drive

// EnsureUserDrive lazily provisions the caller's personal drive.
// ProblemFiles lists one problem's file space (uploaded originals), newest last.
func (s *Service) ProblemFiles(problemSlug string) []FileRecord {
	if s.db != nil {
		return s.sqlProblemFiles(problemSlug)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]FileRecord, 0)
	for _, record := range s.files {
		if record.Category == ProblemFile && record.ProblemSlug == problemSlug && !record.Deleted {
			out = append(out, *record)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// DeleteProblemFile hides the current entry. Object bytes and registry history stay.
func (s *Service) DeleteProblemFile(ctx context.Context, problemSlug, fileID string) error {
	record, err := s.Record(fileID)
	if err != nil || record.Category != ProblemFile || record.ProblemSlug != problemSlug {
		return ErrNotFound
	}
	return s.SoftDelete(ctx, fileID)
}

// MoveProblemFile renames / relocates one problem file (virtual directory:
// the registry path IS the location). Same-path semantics for edits are done
// by the caller uploading a fresh record and deleting the old one.
func (s *Service) MoveProblemFile(problemSlug, fileID, newPath string) (FileRecord, error) {
	if s.db != nil {
		return scanFile(s.db.QueryRow(`UPDATE storage.files SET path=$1,updated_at=now() WHERE id=$2 AND category='problem_file' AND problem_slug=$3 AND deleted_at IS NULL RETURNING `+fileColumns, newPath, fileID, problemSlug))
	}
	s.mu.Lock()
	record, ok := s.files[fileID]
	if !ok || record.Category != ProblemFile || record.ProblemSlug != problemSlug {
		s.mu.Unlock()
		return FileRecord{}, ErrNotFound
	}
	registryPath := newPath
	previous := *record
	record.Name = newPath
	record.Path = newPath
	s.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.Exec(`UPDATE storage.files SET path=$1, updated_at=now() WHERE id=$2`, registryPath, fileID); err != nil {
			s.mu.Lock()
			*record = previous
			s.mu.Unlock()
			return FileRecord{}, err
		}
	}
	return *record, nil
}

func (s *Service) EnsureUserDrive(ctx context.Context, ownerID uuid.UUID, displayName string) (Drive, error) {
	if s.db != nil {
		return s.sqlDrive(ctx, ownerID, displayName)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.ownerDrives[ownerID.String()]; ok {
		drive := *s.drives[id]
		return drive, nil
	}
	drive := Drive{ID: uuid.NewString(), OwnerID: ownerID.String(),
		Name: displayName + "'s drive", CreatedAt: time.Now().UTC()}
	s.drives[drive.ID] = &drive
	s.ownerDrives[ownerID.String()] = drive.ID
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `
			INSERT INTO storage.drives (id, name, bucket, owner_id, created_at)
			VALUES ($1, $2, $3, $4, now())
			ON CONFLICT DO NOTHING`,
			drive.ID, drive.Name, s.bucket, ownerID)
		if err != nil {
			return Drive{}, err
		}
	}
	return drive, nil
}

// Upload stores a new drive file (version 1).
func (s *Service) Upload(ctx context.Context, ownerID uuid.UUID, name, contentType, content string) (DriveNode, error) {
	if strings.TrimSpace(name) == "" || len(name) > 255 {
		return DriveNode{}, ErrInvalid
	}
	drive, err := s.EnsureUserDrive(ctx, ownerID, "")
	if err != nil {
		return DriveNode{}, err
	}
	record, err := s.Put(ctx, UserData, ownerID, "", content, contentType)
	if err != nil {
		return DriveNode{}, err
	}
	node := DriveNode{
		ID: record.ID, DriveID: drive.ID, Name: name, FileID: record.ID,
		Version: 1, Size: record.Size, UpdatedAt: time.Now().UTC(),
	}
	if err := s.persistVersion(ctx, node, *record, true); err != nil {
		return DriveNode{}, err
	}
	if s.db != nil {
		return node, nil
	}
	s.mu.Lock()
	s.nodes[node.ID] = &node
	s.byDrive[drive.ID] = append(s.byDrive[drive.ID], node.ID)
	s.versions[node.ID] = append(s.versions[node.ID], Version{VersionNo: 1, FileID: record.ID, Size: record.Size, Checksum: record.Checksum, CreatedAt: node.UpdatedAt})
	s.mu.Unlock()
	return node, nil
}

// NewVersion adds another immutable version to an existing drive file.
func (s *Service) NewVersion(ctx context.Context, ownerID uuid.UUID, nodeID, contentType, content string) (DriveNode, error) {
	if s.db != nil {
		return s.sqlNewVersion(ctx, ownerID, nodeID, contentType, content)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	node, ok := s.nodes[nodeID]
	if !ok {
		return DriveNode{}, ErrNotFound
	}
	drive := s.drives[node.DriveID]
	if drive == nil || drive.OwnerID != ownerID.String() {
		return DriveNode{}, ErrForbidden
	}
	// Release while uploading; serialize the version transition after the upload.
	s.mu.Unlock()
	record, err := s.Put(ctx, UserData, ownerID, "", content, contentType)
	s.mu.Lock()
	if err != nil {
		return DriveNode{}, err
	}
	next := *node
	next.FileID = record.ID
	next.Version++
	next.Size = record.Size
	next.UpdatedAt = time.Now().UTC()
	next.DeletedAt = nil
	if err := s.persistVersion(ctx, next, *record, false); err != nil {
		return DriveNode{}, err
	}
	*node = next
	s.versions[node.ID] = append(s.versions[node.ID], Version{VersionNo: next.Version, FileID: record.ID, Size: record.Size, Checksum: record.Checksum, CreatedAt: next.UpdatedAt})
	return next, nil
}

// Nodes lists the drive's files (including soft-deleted ones for history).
func (s *Service) Nodes(ownerID uuid.UUID) ([]DriveNode, error) {
	if s.db != nil {
		return s.sqlNodes(ownerID)
	}
	drive, err := s.EnsureUserDrive(context.Background(), ownerID, "")
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]DriveNode, 0, len(s.byDrive[drive.ID]))
	for _, id := range s.byDrive[drive.ID] {
		out = append(out, *s.nodes[id])
	}
	return out, nil
}

// Versions returns the immutable history of one node's file.
func (s *Service) Versions(ownerID, nodeID uuid.UUID) ([]Version, error) {
	if s.db != nil {
		return s.sqlVersions(ownerID, nodeID)
	}
	s.mu.RLock()
	node, ok := s.nodes[nodeID.String()]
	s.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	s.mu.RLock()
	drive := s.drives[node.DriveID]
	s.mu.RUnlock()
	if drive.OwnerID != ownerID.String() {
		return nil, ErrForbidden
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Version(nil), s.versions[node.ID]...), nil
}

// Delete soft-deletes a drive file (history stays).
func (s *Service) Delete(ctx context.Context, ownerID, nodeID uuid.UUID) error {
	if s.db != nil {
		return s.sqlDeleteNode(ctx, ownerID, nodeID)
	}
	s.mu.RLock()
	node, ok := s.nodes[nodeID.String()]
	s.mu.RUnlock()
	if !ok {
		return ErrNotFound
	}
	s.mu.RLock()
	drive := s.drives[node.DriveID]
	s.mu.RUnlock()
	if drive.OwnerID != ownerID.String() {
		return ErrForbidden
	}
	now := time.Now().UTC()
	s.mu.Lock()
	node.DeletedAt = &now
	s.mu.Unlock()
	return s.SoftDelete(ctx, node.FileID)
}

// RestoreVersion rolls the file forward to a historical version by writing
// it as a NEW version (history is immutable).
func (s *Service) RestoreVersion(ctx context.Context, ownerID, nodeID uuid.UUID, versionNo int) (DriveNode, error) {
	versions, err := s.Versions(ownerID, nodeID)
	if err != nil {
		return DriveNode{}, err
	}

	var target Version
	found := false
	for _, v := range versions {
		if v.VersionNo == versionNo {
			target = v
			found = true
		}
	}
	if !found {
		return DriveNode{}, ErrNotFound
	}
	var record FileRecord
	if s.db != nil {
		record, err = s.fileRow(ctx, target.FileID)
	} else {
		s.mu.RLock()
		f := s.files[target.FileID]
		if f == nil {
			err = ErrNotFound
		} else {
			record = *f
		}
		s.mu.RUnlock()
	}
	if err != nil {
		return DriveNode{}, err
	}
	content, err := s.readObject(ctx, record)
	if err != nil {
		return DriveNode{}, err
	}
	return s.NewVersion(ctx, ownerID, nodeID.String(), record.ContentType, content)
}
