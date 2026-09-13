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
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"hsoj/internal/store"
)

const DefaultBucket = "hsoj-files"

var (
	ErrNotFound  = errors.New("file not found")
	ErrForbidden = errors.New("permission denied")
	ErrInvalid   = errors.New("invalid storage request")
)

// FileRecord is the registry entry for one stored object version.
type FileRecord struct {
	ID          string    `json:"id"`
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
	// beforeInsert checkpoints dependent state (auth users) before the
	// first drive row lands, keeping the owner foreign key valid.
	beforeInsert func(context.Context)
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
		if err := s.loadRegistry(context.Background()); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Service) loadRegistry(ctx context.Context) error {
	st := &store.Store{DB: s.db}
	rows, err := st.LoadFileRegistry(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		s.files[row.ID] = &FileRecord{
			ID: row.ID, ObjectKey: row.ObjectKey, ContentType: row.ContentType,
			Checksum: row.Checksum.String, Size: row.Size, Deleted: row.Deleted,
		}
	}
	// Drive tree (only rows this deployment owns).
	driveRows, err := s.db.QueryContext(ctx, `
		SELECT d.id::text, COALESCE(d.owner_id::text,''), d.name, d.created_at
		FROM storage.drives d WHERE d.owner_id IS NOT NULL`)
	if err != nil {
		return err
	}
	defer driveRows.Close()
	for driveRows.Next() {
		var d Drive
		if err := driveRows.Scan(&d.ID, &d.OwnerID, &d.Name, &d.CreatedAt); err != nil {
			return err
		}
		s.drives[d.ID] = &d
		s.ownerDrives[d.OwnerID] = d.ID
	}
	if err := driveRows.Err(); err != nil {
		return err
	}
	nodeRows, err := s.db.QueryContext(ctx, `
		SELECT f.id::text, f.drive_id::text, f.path, COALESCE(f.object_key,''), f.size_bytes,
		       COALESCE(f.checksum_sha256,''), f.deleted_at, f.updated_at
		FROM storage.files f JOIN storage.drives d ON d.id = f.drive_id
		WHERE d.owner_id IS NOT NULL`)
	if err != nil {
		return err
	}
	defer nodeRows.Close()
	for nodeRows.Next() {
		var node DriveNode
		var fileID, checksum string
		if err := nodeRows.Scan(&node.ID, &node.DriveID, &node.Name, &fileID, &node.Size, &checksum, &node.DeletedAt, &node.UpdatedAt); err != nil {
			return err
		}
		node.FileID = fileID
		s.nodes[node.ID] = &node
		s.byDrive[node.DriveID] = append(s.byDrive[node.DriveID], node.ID)
		s.versions[node.ID] = append(s.versions[node.ID], Version{
			VersionNo: 1, FileID: fileID, Size: node.Size, Checksum: checksum,
			CreatedAt: node.UpdatedAt,
		})
	}
	return nodeRows.Err()
}

func (s *Service) objectKey(fileID string, version int) string {
	return fmt.Sprintf("files/%s/v%d", fileID, version)
}

// Put stores content and returns the registry record.  With MinIO attached
// the bytes go to the object store; otherwise they ride in the record
// (fallback mode only).
func (s *Service) Put(ctx context.Context, content, contentType string) (*FileRecord, error) {
	if content == "" {
		return nil, ErrInvalid
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	sum := sha256.Sum256([]byte(content))
	fileID := uuid.NewString()
	key := s.objectKey(fileID, 1)
	if s.client != nil {
		_, err := s.client.PutObject(ctx, s.bucket, key, strings.NewReader(content), int64(len(content)),
			minio.PutObjectOptions{ContentType: contentType})
		if err != nil {
			return nil, err
		}
	}
	record := &FileRecord{
		ID: fileID, ObjectKey: key, ContentType: contentType,
		Checksum: hex.EncodeToString(sum[:]), Size: int64(len(content)),
		CreatedAt: time.Now().UTC(),
	}
	if s.client == nil {
		record.content = content
	}
	s.mu.Lock()
	s.files[fileID] = record
	s.mu.Unlock()
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `
			INSERT INTO storage.files (id, drive_id, parent_id, kind, path, object_key,
			                           content_type, size_bytes, checksum_sha256, created_by, updated_at)
			VALUES ($1, NULL, NULL, 'file', $2, $3, $4, $5, $6, NULL, now())`,
			fileID, "registry/"+fileID, key, contentType, record.Size, record.Checksum)
		if err != nil {
			return nil, err
		}
	}
	return record, nil
}

// Get returns the full content of one file by id.
func (s *Service) Get(ctx context.Context, fileID string) (string, error) {
	s.mu.RLock()
	record, ok := s.files[fileID]
	s.mu.RUnlock()
	if !ok || record.Deleted {
		return "", ErrNotFound
	}
	if s.client == nil {
		if record.content == "" {
			return "", ErrNotFound
		}
		return record.content, nil
	}
	object, err := s.client.GetObject(ctx, s.bucket, record.ObjectKey, minio.GetObjectOptions{})
	if err != nil {
		return "", err
	}
	defer object.Close()
	raw, err := io.ReadAll(object)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// Presign returns a short-lived download URL (MinIO deployments); ok=false
// when only the in-memory fallback is active.
func (s *Service) Presign(ctx context.Context, fileID string) (string, bool, error) {
	s.mu.RLock()
	record, ok := s.files[fileID]
	s.mu.RUnlock()
	if !ok || record.Deleted {
		return "", false, ErrNotFound
	}
	if s.client == nil {
		return "", false, nil
	}
	url, err := s.client.PresignedGetObject(ctx, s.bucket, record.ObjectKey, 5*time.Minute, nil)
	if err != nil {
		return "", false, err
	}
	return url.String(), true, nil
}

// SoftDelete hides a file while keeping registry + object history.
func (s *Service) SoftDelete(ctx context.Context, fileID string) error {
	s.mu.Lock()
	record, ok := s.files[fileID]
	if ok {
		record.Deleted = true
	}
	s.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `UPDATE storage.files SET deleted_at = now() WHERE id = $1`, fileID)
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Cloud drive

// BeforeDriveInsert lets the API checkpoint dependent state (auth users)
// before the first drive row lands, keeping the owner foreign key valid.
func (s *Service) BeforeDriveInsert(hook func(context.Context)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeInsert = hook
}

// EnsureUserDrive lazily provisions the caller's personal drive.
func (s *Service) EnsureUserDrive(ctx context.Context, ownerID uuid.UUID, displayName string) (Drive, error) {
	s.mu.Lock()
	if id, ok := s.ownerDrives[ownerID.String()]; ok {
		drive := *s.drives[id]
		s.mu.Unlock()
		return drive, nil
	}
	hook := s.beforeInsert
	needsDB := s.db != nil
	s.mu.Unlock()
	if hook != nil && needsDB {
		hook(ctx)
		s.mu.Lock()
		if id, ok := s.ownerDrives[ownerID.String()]; ok {
			drive := *s.drives[id]
			s.mu.Unlock()
			return drive, nil
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	drive := Drive{ID: uuid.NewString(), OwnerID: ownerID.String(),
		Name: displayName + "'s drive", CreatedAt: time.Now().UTC()}
	s.drives[drive.ID] = &drive
	s.ownerDrives[ownerID.String()] = drive.ID
	s.mu.Unlock()
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `
			INSERT INTO storage.drives (id, workspace_id, name, bucket, is_private, owner_id, created_at)
			VALUES ($1, NULL, $2, $3, true, $4, now())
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
	record, err := s.Put(ctx, content, contentType)
	if err != nil {
		return DriveNode{}, err
	}
	drive, err := s.EnsureUserDrive(ctx, ownerID, "")
	if err != nil {
		return DriveNode{}, err
	}
	node := DriveNode{
		ID: uuid.NewString(), DriveID: drive.ID, Name: name, FileID: record.ID,
		Version: 1, Size: record.Size, UpdatedAt: time.Now().UTC(),
	}
	s.mu.Lock()
	s.nodes[node.ID] = &node
	s.byDrive[drive.ID] = append(s.byDrive[drive.ID], node.ID)
	s.versions[node.ID] = append(s.versions[node.ID], Version{
		VersionNo: 1, FileID: node.FileID, Size: record.Size,
		Checksum: record.Checksum, CreatedAt: node.UpdatedAt,
	})
	s.mu.Unlock()
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `
			UPDATE storage.files SET drive_id = $2, path = $3, object_key = $4,
			       checksum_sha256 = $5, created_by = $6, updated_at = now()
			WHERE id = $1`,
			record.ID, drive.ID, "drive/"+drive.ID+"/"+node.ID, record.ObjectKey,
			record.Checksum, ownerID)
		if err != nil {
			return DriveNode{}, err
		}
	}
	return node, nil
}

// NewVersion adds another immutable version to an existing drive file.
func (s *Service) NewVersion(ctx context.Context, ownerID uuid.UUID, nodeID, contentType, content string) (DriveNode, error) {
	s.mu.RLock()
	node, ok := s.nodes[nodeID]
	driveID := ""
	if ok {
		if d, dok := s.drives[node.DriveID]; dok {
			driveID = d.ID
		}
	}
	versionNo := 0
	if ok {
		versionNo = node.Version
	}
	s.mu.RUnlock()
	if !ok || driveID == "" {
		return DriveNode{}, ErrNotFound
	}
	s.mu.RLock()
	drive := s.drives[node.DriveID]
	s.mu.RUnlock()
	if drive.OwnerID != ownerID.String() {
		return DriveNode{}, ErrForbidden
	}
	record, err := s.Put(ctx, content, contentType)
	if err != nil {
		return DriveNode{}, err
	}
	versionNo++
	s.mu.Lock()
	node.FileID = record.ID
	node.Version = versionNo
	node.Size = record.Size
	node.UpdatedAt = time.Now().UTC()
	node.DeletedAt = nil
	s.versions[node.ID] = append(s.versions[node.ID], Version{
		VersionNo: versionNo, FileID: record.ID, Size: record.Size,
		Checksum: record.Checksum, CreatedAt: node.UpdatedAt,
	})
	s.mu.Unlock()
	return *node, nil
}

// Nodes lists the drive's files (including soft-deleted ones for history).
func (s *Service) Nodes(ownerID uuid.UUID) ([]DriveNode, error) {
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
	s.mu.RLock()
	node := s.nodes[nodeID.String()]
	current := node.FileID
	s.mu.RUnlock()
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
	// Resolve the historical bytes: fallback records carry inline content,
	// MinIO records stream from the version's object key.
	s.mu.RLock()
	record, known := s.files[target.FileID]
	s.mu.RUnlock()
	contentType := "application/octet-stream"
	content := ""
	if known {
		contentType = record.ContentType
		content = record.content
	}
	if s.client != nil {
		object, err := s.client.GetObject(ctx, s.bucket, s.objectKey(target.FileID, 1), minio.GetObjectOptions{})
		if err == nil {
			if raw, readErr := io.ReadAll(object); readErr == nil {
				content = string(raw)
			}
			object.Close()
		}
	}
	if content == "" {
		return DriveNode{}, ErrNotFound
	}
	_ = current
	return s.NewVersion(ctx, ownerID, nodeID.String(), contentType, content)
}
