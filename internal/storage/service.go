// Package storage owns binary content: objects live in MinIO (bucket
// hsoj-files) and PostgreSQL stores immutable file references and whole-tree
// operation snapshots. When MinIO or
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
)

const DefaultBucket = "hsoj-files"
const DefaultJudgeArtifactBucket = "hsoj-judge-artifacts"

type Category string

const (
	TestData          Category = "testdata"
	UserData          Category = "userdata"
	Assets            Category = "assets"
	ProblemFile       Category = "problem_file"
	JudgeArtifact     Category = "judge_artifact"
	ContestBatchInput Category = "contest_batch_input"
)

var (
	ErrNotFound         = errors.New("file not found")
	ErrForbidden        = errors.New("permission denied")
	ErrInvalid          = errors.New("invalid storage request")
	ErrSharePassword    = errors.New("share password is incorrect")
	ErrShareRateLimited = errors.New("share password attempts are rate limited")
	ErrShareLimit       = errors.New("share exceeds the download size limit")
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
	ID         string    `json:"id"`
	OwnerID    string    `json:"ownerId"`
	Name       string    `json:"name"`
	CreatedAt  time.Time `json:"createdAt"`
	RevisionNo int64     `json:"revision"`
}

type Service struct {
	problemRevisionHook ProblemFileRevisionHook
	problemFileHead     func(string) uuid.UUID
	mu                  sync.RWMutex

	client         *minio.Client
	artifactClient *minio.Client
	bucket         string
	artifactBucket string
	db             *sql.DB
	// durableFallback keeps registry rows when no database is attached.
	durableFallback bool

	files                     map[string]*FileRecord
	drives                    map[string]*Drive
	ownerDrives               map[string]string                // ownerID -> driveID
	driveSnapshots            map[string]map[int64][]TreeEntry // driveID -> revision -> snapshot (isolated fixtures only)
	driveHistory              map[string][]DriveHistoryItem    // driveID -> operations (isolated fixtures only)
	driveShares               map[string]*driveShareState
	drivePendingUploads       map[string]pendingDriveUpload    // isolated fixture fallback; production metadata lives in PostgreSQL
	problemHistory            map[string][]problemFileSnapshot // isolated fixtures only
	statementAttachments      map[string]map[string]bool       // isolated fixtures only; problem slug -> file id
	judgeArtifactScopes       map[string]JudgeArtifactScope
	maxContestBatchInputBytes int64
}

// SetMaxContestBatchInputBytes overrides the maximum accepted staged request
// size for contest batch uploads. Non-positive values keep the package default.
func (s *Service) SetMaxContestBatchInputBytes(limit int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxContestBatchInputBytes = limit
}

func (s *Service) maxBatchInputBytes() int64 {
	if s == nil {
		return defaultBatchInputBytes
	}
	s.mu.RLock()
	limit := s.maxContestBatchInputBytes
	s.mu.RUnlock()
	if limit <= 0 {
		return defaultBatchInputBytes
	}
	return limit
}

// New builds the storage service.  endpoint/access/secret may be empty for
// an in-memory fallback; db may be nil likewise.
func New(endpoint, accessKey, secretKey, bucket string, useSSL bool, db *sql.DB) (*Service, error) {
	return NewWithJudgeArtifactStorage(endpoint, accessKey, secretKey, bucket, DefaultJudgeArtifactBucket, "", "", useSSL, db)
}

func NewWithJudgeArtifactBucket(endpoint, accessKey, secretKey, bucket, artifactBucket string, useSSL bool, db *sql.DB) (*Service, error) {
	return NewWithJudgeArtifactStorage(endpoint, accessKey, secretKey, bucket, artifactBucket, "", "", useSSL, db)
}

// NewWithJudgeArtifactStorage accepts a separate read-only MinIO identity for
// judge artifacts. Empty alternate credentials retain the main client for
// compatibility with isolated fixtures and existing self-hosted configs.
func NewWithJudgeArtifactStorage(endpoint, accessKey, secretKey, bucket, artifactBucket, artifactAccessKey, artifactSecretKey string, useSSL bool, db *sql.DB) (*Service, error) {
	if (endpoint != "" || accessKey != "" || secretKey != "") && (endpoint == "" || accessKey == "" || secretKey == "") {
		return nil, fmt.Errorf("MinIO requires MINIO_ENDPOINT, MINIO_ACCESS_KEY and MINIO_SECRET_KEY together; leave all three empty for memory-only file storage")
	}
	if (artifactAccessKey == "") != (artifactSecretKey == "") {
		return nil, fmt.Errorf("judge artifact MinIO access and secret keys must be configured together")
	}
	s := &Service{
		bucket: bucket, db: db,
		files: map[string]*FileRecord{}, drives: map[string]*Drive{},
		ownerDrives:    map[string]string{},
		driveSnapshots: map[string]map[int64][]TreeEntry{}, driveHistory: map[string][]DriveHistoryItem{},
		driveShares:          map[string]*driveShareState{},
		drivePendingUploads:  map[string]pendingDriveUpload{},
		problemHistory:       map[string][]problemFileSnapshot{},
		statementAttachments: map[string]map[string]bool{},
		judgeArtifactScopes:  map[string]JudgeArtifactScope{},
		durableFallback:      db == nil,
	}
	if s.bucket == "" {
		s.bucket = DefaultBucket
	}
	s.artifactBucket = artifactBucket
	if s.artifactBucket == "" {
		s.artifactBucket = DefaultJudgeArtifactBucket
	}
	if s.artifactBucket == s.bucket {
		return nil, fmt.Errorf("judge artifact bucket must be separate from the general file bucket")
	}
	if endpoint != "" && accessKey != "" {
		client, err := minio.New(endpoint, &minio.Options{
			Creds: credentials.NewStaticV4(accessKey, secretKey, ""), Secure: useSSL,
		})
		if err != nil {
			return nil, err
		}
		s.client = client
		s.artifactClient = client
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
	if artifactAccessKey != "" {
		if endpoint == "" {
			return nil, fmt.Errorf("MINIO_ENDPOINT is required for the judge artifact MinIO identity")
		}
		client, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(artifactAccessKey, artifactSecretKey, ""), Secure: useSSL})
		if err != nil {
			return nil, fmt.Errorf("initialize judge artifact MinIO client: %w", err)
		}
		s.artifactClient = client
	}
	if db != nil {
		var ready bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM storage.files)`).Scan(&ready); err != nil {
			return nil, fmt.Errorf("initialize file registry: %w", err)
		}
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM storage.problem_file_revisions)`).Scan(&ready); err != nil {
			return nil, fmt.Errorf("initialize problem file revisions: %w", err)
		}
		if err := validateDriveSchema(db); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Service) bucketFor(record FileRecord) string {
	if record.Category == JudgeArtifact {
		return s.artifactBucket
	}
	return s.bucket
}

func (s *Service) clientFor(record FileRecord) *minio.Client {
	if record.Category == JudgeArtifact {
		return s.artifactClient
	}
	return s.client
}

// validateDriveSchema is structural/read-only startup validation. The only
// data check is the new conversion marker; the runtime never reads legacy
// drive_nodes/file_versions/node_history formats.
func validateDriveSchema(db *sql.DB) error {
	queries := []string{
		`SELECT id,owner_id,revision_no,tree_format_version FROM storage.drives LIMIT 0`,
		`SELECT id,drive_id,revision_no,action,actor_id,request_hash,changes FROM storage.drive_operations LIMIT 0`,
		`SELECT operation_id,owner_id,expected_revision,fingerprint,directory_path,entries,files,expires_at,terminal_hash,terminal_result FROM storage.drive_pending_uploads LIMIT 0`,
		`SELECT operation_id,entry_id,path,name,kind,file_id,size_bytes,created_at,content_type,checksum,implicit FROM storage.drive_operation_entries LIMIT 0`,
		`SELECT id,capability_id,drive_id,password_hash,expires_at,revoked_at,created_at,updated_at FROM storage.drive_shares LIMIT 0`,
		`SELECT share_id,ordinal,file_id,archive_path,name,size_bytes,content_type,checksum FROM storage.drive_share_files LIMIT 0`,
		`SELECT share_id,ordinal,entry_id,path,name,kind,file_count FROM storage.drive_share_selections LIMIT 0`,
		`SELECT share_id,client_key,window_started_at,failed_attempts FROM storage.drive_share_rate_limits LIMIT 0`,
	}
	for _, query := range queries {
		rows, err := db.Query(query)
		if err != nil {
			return fmt.Errorf("initialize personal drive schema; apply the canonical schema and API grants: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("initialize personal drive schema: %w", err)
		}
	}
	var canUpdateDrives, canWriteOperations, canWriteEntries, canInsertShares, canUpdateShares, canWriteShareFiles, canWriteSelections, canUpdateShareLimits, canInsertPending, canUpdatePending, canDeletePending bool
	if err := db.QueryRow(`SELECT
	 has_table_privilege(current_user,'storage.drives','UPDATE'),
	 has_table_privilege(current_user,'storage.drive_operations','INSERT'),
	 has_table_privilege(current_user,'storage.drive_operation_entries','INSERT'),
	 has_table_privilege(current_user,'storage.drive_shares','INSERT'),
	 has_table_privilege(current_user,'storage.drive_shares','UPDATE'),
	 has_table_privilege(current_user,'storage.drive_share_files','INSERT'),
	 has_table_privilege(current_user,'storage.drive_share_selections','INSERT'),
	 has_table_privilege(current_user,'storage.drive_share_rate_limits','UPDATE'),
	 has_table_privilege(current_user,'storage.drive_pending_uploads','INSERT'),
	 has_table_privilege(current_user,'storage.drive_pending_uploads','UPDATE'),
	 has_table_privilege(current_user,'storage.drive_pending_uploads','DELETE')`).Scan(
		&canUpdateDrives, &canWriteOperations, &canWriteEntries, &canInsertShares, &canUpdateShares, &canWriteShareFiles, &canWriteSelections, &canUpdateShareLimits, &canInsertPending, &canUpdatePending, &canDeletePending); err != nil {
		return fmt.Errorf("validate personal drive API grants: %w", err)
	}
	if !canUpdateDrives || !canWriteOperations || !canWriteEntries || !canInsertShares || !canUpdateShares || !canWriteShareFiles || !canWriteSelections || !canUpdateShareLimits || !canInsertPending || !canUpdatePending || !canDeletePending {
		return fmt.Errorf("validate personal drive API grants: hsoj_api is missing required INSERT/UPDATE privileges")
	}
	var unconverted int
	if err := db.QueryRow(`SELECT count(*) FROM storage.drives WHERE tree_format_version<>1`).Scan(&unconverted); err != nil {
		return fmt.Errorf("validate personal drive conversion marker: %w", err)
	}
	if unconverted != 0 {
		return fmt.Errorf("personal drive conversion is incomplete for %d drive(s); run the offline migration before starting the API", unconverted)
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
	if category == ProblemFile {
		record, err := s.PrepareProblemFile(ctx, ownerID, problemSlug, name, content, contentType)
		if err != nil {
			return nil, err
		}
		if err := s.CommitProblemFiles(ctx, ownerID, problemSlug, uuid.New(), "upload", "上传题目文件", []FileRecord{*record}, nil); err != nil {
			return nil, err
		}
		return record, nil
	}
	record, err := s.prepareObject(ctx, category, ownerID, problemSlug, name, content, contentType)
	if err != nil {
		return nil, err
	}
	if s.db != nil {
		if err := insertFile(ctx, s.db, *record); err != nil {
			return nil, err
		}
	} else {
		s.mu.Lock()
		s.files[record.ID] = record
		s.mu.Unlock()
	}
	return record, nil
}

// Preparing immutable bytes never publishes a partially completed file batch.
func (s *Service) PrepareProblemFile(ctx context.Context, owner uuid.UUID, slug, path, content, contentType string) (*FileRecord, error) {
	return s.prepareObject(ctx, ProblemFile, owner, slug, path, content, contentType)
}

// PrepareUserData stages immutable personal-drive bytes in object storage but
// does not register them. Drive batches call this for every file first, then
// publish all registry rows and one complete tree snapshot in a transaction.
func (s *Service) PrepareUserData(ctx context.Context, owner uuid.UUID, name, content, contentType string) (*FileRecord, error) {
	if !validTreePath(name) {
		return nil, ErrInvalid
	}
	return s.prepareObject(ctx, UserData, owner, "", name, content, contentType)
}

func (s *Service) prepareObject(ctx context.Context, category Category, ownerID uuid.UUID, problemSlug, name, content, contentType string) (*FileRecord, error) {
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
	client := s.clientFor(record)
	if client == nil {
		return record.content, nil
	}
	object, err := client.GetObject(ctx, s.bucketFor(record), record.ObjectKey, minio.GetObjectOptions{})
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

// OpenRecord opens an authorized record for streaming. When start is negative,
// the complete object is returned; otherwise [start,end] is read inclusively.
// Authorization and registry resolution are the caller's responsibility.
func (s *Service) OpenRecord(ctx context.Context, record FileRecord, start, end int64) (io.ReadCloser, error) {
	if start < 0 {
		client := s.clientFor(record)
		if client == nil {
			return io.NopCloser(strings.NewReader(record.content)), nil
		}
		return client.GetObject(ctx, s.bucketFor(record), record.ObjectKey, minio.GetObjectOptions{})
	}
	if start > end || start < 0 || end >= record.Size {
		return nil, ErrInvalid
	}
	client := s.clientFor(record)
	if client == nil {
		if end >= int64(len(record.content)) {
			return nil, ErrNotFound
		}
		return io.NopCloser(strings.NewReader(record.content[start : end+1])), nil
	}
	options := minio.GetObjectOptions{}
	if err := options.SetRange(start, end); err != nil {
		return nil, err
	}
	return client.GetObject(ctx, s.bucketFor(record), record.ObjectKey, options)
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

// ProblemFiles reads only the current whole-problem snapshot.
func (s *Service) ProblemFiles(slug string) []FileRecord {
	files, err := s.currentProblemFiles(context.Background(), slug)
	if err != nil {
		panic(err)
	}
	return files
}

// EnsureUserDrive lazily provisions the caller's personal drive.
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
		Name: displayName + "'s drive", CreatedAt: time.Now().UTC(), RevisionNo: 0}
	s.drives[drive.ID] = &drive
	s.ownerDrives[ownerID.String()] = drive.ID
	s.driveSnapshots[drive.ID] = map[int64][]TreeEntry{0: {}}
	return drive, nil
}
