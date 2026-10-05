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
	"hsoj/internal/store"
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
	// beforeInsert checkpoints dependent state (auth users) before the
	// first drive row lands, keeping the owner foreign key valid.
	// durableFallback keeps registry rows when no database is attached.
	durableFallback bool

	files       map[string]*FileRecord
	drives      map[string]*Drive
	nodes       map[string]*DriveNode // nodeID -> node
	byDrive     map[string][]string   // driveID -> nodeIDs (insertion order)
	ownerDrives map[string]string     // ownerID -> driveID
	versions    map[string][]Version // fileID -> versions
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
		if err := s.loadRegistry(context.Background()); err != nil {
			return nil, fmt.Errorf("load PostgreSQL file registry (verify schema matches db/schema.sql; rebuild pre-release development database with schema.sql and seed.sql): %w", err)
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
		record := &FileRecord{
			ID: row.ID, ObjectKey: row.ObjectKey, ContentType: row.ContentType,
			Checksum: row.Checksum.String, Size: row.Size, Deleted: row.Deleted,
			Category: Category(row.Category), OwnerID: row.OwnerID, ProblemSlug: row.ProblemSlug, CreatedAt: row.CreatedAt,
		}
		// 题目文件空间：path 列存 problem-file/<slug>/<相对路径>，回填 Name。
		if record.Category == ProblemFile {
			rest := strings.TrimPrefix(row.Path, "problem-file/"+record.ProblemSlug+"/")
			if rest != row.Path && rest != "" {
				record.Name = rest
				record.Path = rest
			}
		}
		s.files[row.ID] = record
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
 SELECT n.id::text,n.drive_id::text,n.name,n.file_id::text,f.size_bytes,f.deleted_at,n.updated_at,
 (SELECT max(version_no) FROM storage.file_versions v WHERE v.file_id=n.id)
 FROM storage.drive_nodes n JOIN storage.files f ON f.id=n.file_id`)
	if err != nil {
		return err
	}
	defer nodeRows.Close()
	for nodeRows.Next() {
		var n DriveNode
		if err := nodeRows.Scan(&n.ID, &n.DriveID, &n.Name, &n.FileID, &n.Size, &n.DeletedAt, &n.UpdatedAt, &n.Version); err != nil {
			return err
		}
		s.nodes[n.ID] = &n
		s.byDrive[n.DriveID] = append(s.byDrive[n.DriveID], n.ID)
	}
	if err := nodeRows.Err(); err != nil {
		return err
	}
	rowsV, err := s.db.QueryContext(ctx, `SELECT file_id::text,version_no,registry_file_id::text,size_bytes,checksum,created_at FROM storage.file_versions ORDER BY version_no`)
	if err != nil {
		return err
	}
	defer rowsV.Close()
	for rowsV.Next() {
		var id string
		var v Version
		if err := rowsV.Scan(&id, &v.VersionNo, &v.FileID, &v.Size, &v.Checksum, &v.CreatedAt); err != nil {
			return err
		}
		s.versions[id] = append(s.versions[id], v)
	}
	if err := rowsV.Err(); err != nil {
		return err
	}
	return nil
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
	key := string(category) + "/" + fileID
	if s.client != nil {
		_, err := s.client.PutObject(ctx, s.bucket, key, strings.NewReader(content), int64(len(content)),
			minio.PutObjectOptions{ContentType: contentType})
		if err != nil {
			return nil, err
		}
	}
	registryPath := "registry/" + fileID
	if category == ProblemFile {
		registryPath = "problem-file/" + problemSlug + "/" + name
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
	s.mu.Lock()
	s.files[fileID] = record
	s.mu.Unlock()
	return record, nil
}

// Get returns the full content of one file by id.
func (s *Service) Get(ctx context.Context, fileID string) (string, error) {
	record, err := s.Record(fileID)
	if err != nil {
		return "", err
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

// EnsureUserDrive lazily provisions the caller's personal drive.
// ProblemFiles lists one problem's file space (uploaded originals), newest last.
func (s *Service) ProblemFiles(problemSlug string) []FileRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]FileRecord, 0)
	for _, record := range s.files {
		if record.Category == ProblemFile && record.ProblemSlug == problemSlug {
			out = append(out, *record)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// DeleteProblemFile removes one registry entry (and its object when stored).
func (s *Service) DeleteProblemFile(ctx context.Context, problemSlug, fileID string) error {
	s.mu.Lock()
	record, ok := s.files[fileID]
	if !ok || record.Category != ProblemFile || record.ProblemSlug != problemSlug {
		s.mu.Unlock()
		return ErrNotFound
	}
	delete(s.files, fileID)
	s.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM storage.files WHERE id=$1`, fileID); err != nil {
			return err
		}
	}
	if s.client != nil {
		_ = s.client.RemoveObject(ctx, s.bucket, record.ObjectKey, minio.RemoveObjectOptions{})
	}
	return nil
}

// MoveProblemFile renames / relocates one problem file (virtual directory:
// the registry path IS the location). Same-path semantics for edits are done
// by the caller uploading a fresh record and deleting the old one.
func (s *Service) MoveProblemFile(problemSlug, fileID, newPath string) (FileRecord, error) {
	s.mu.Lock()
	record, ok := s.files[fileID]
	if !ok || record.Category != ProblemFile || record.ProblemSlug != problemSlug {
		s.mu.Unlock()
		return FileRecord{}, ErrNotFound
	}
	registryPath := "problem-file/" + problemSlug + "/" + newPath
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
	s.mu.Lock()
	s.nodes[node.ID] = &node
	s.byDrive[drive.ID] = append(s.byDrive[drive.ID], node.ID)
	s.versions[node.ID] = append(s.versions[node.ID], Version{VersionNo: 1, FileID: record.ID, Size: record.Size, Checksum: record.Checksum, CreatedAt: node.UpdatedAt})
	s.mu.Unlock()
	return node, nil
}

// NewVersion adds another immutable version to an existing drive file.
func (s *Service) NewVersion(ctx context.Context, ownerID uuid.UUID, nodeID, contentType, content string) (DriveNode, error) {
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
	if s.client != nil && known {
		object, err := s.client.GetObject(ctx, s.bucket, record.ObjectKey, minio.GetObjectOptions{})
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
	return s.NewVersion(ctx, ownerID, nodeID.String(), contentType, content)
}
