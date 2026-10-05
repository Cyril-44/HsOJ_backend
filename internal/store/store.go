// Package store owns the durable PostgreSQL foundation: connection setup,
// the per-service document checkpoint table (store.service_state, for the
// low-volume services) and the per-entity table (state.entities, for the
// services that scale with problems and submissions).  Mutations persist
// only what changed — O(changed entities), never O(total state) — and
// every service reloads its rows from PostgreSQL at boot, making the
// database the system of record while the in-memory maps stay the hot
// working set.  All statements are parameterized; identifiers are
// compile-time constants.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
)

type Store struct {
	DB *sql.DB
}

// Open connects (pgx stdlib) and pings the database.
func Open(databaseURL string) (*Store, error) {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &Store{DB: db}, nil
}

// SaveState checkpoints one service's aggregate state document.
func (s *Store) SaveState(ctx context.Context, service string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `
		INSERT INTO store.service_state (service, data, revision, updated_at)
		VALUES ($1, $2, 2, now())
		ON CONFLICT (service) DO UPDATE
		  SET data = EXCLUDED.data, revision = store.service_state.revision + 1, updated_at = now()`,
		service, raw)
	return err
}

// LoadStateInto reads a checkpoint and re-imports it through the service's
// ImportState.  The concrete snapshot type is recovered by round-tripping
// the raw JSON through the export document shape.
type stateEnvelope struct {
	Data json.RawMessage `json:"data"`
}

// LoadStateInto restores one service from its checkpoint document.  The
// caller supplies a stateful service; the snapshot type is decoded from the
// stored document via the service's own export shape.
func (s *Store) LoadStateInto(ctx context.Context, service string, importer interface {
	ImportState(any) error
	ExportState() any
}) (bool, error) {
	raw, ok, err := s.LoadRaw(ctx, service)
	if err != nil || !ok {
		return ok, err
	}
	// ExportState returns a pointer to the service's concrete snapshot
	// type; allocate a fresh value of that type, decode into it, and hand
	// it to ImportState (which asserts the concrete pointer type).
	sample := importer.ExportState()
	if sample == nil {
		return true, fmt.Errorf("service %s exports nil state", service)
	}
	concrete := reflect.ValueOf(sample).Type()
	if concrete.Kind() == reflect.Ptr {
		concrete = concrete.Elem()
	}
	fresh := reflect.New(concrete).Interface()
	if err := json.Unmarshal(raw, fresh); err != nil {
		return true, fmt.Errorf("decode %s state: %w", service, err)
	}
	if err := importer.ImportState(fresh); err != nil {
		return true, fmt.Errorf("import %s state: %w", service, err)
	}
	return true, nil
}

// LoadRaw returns the raw checkpoint bytes.
func (s *Store) LoadRaw(ctx context.Context, service string) ([]byte, bool, error) {
	var raw []byte
	err := s.DB.QueryRowContext(ctx, `SELECT data FROM store.service_state WHERE service = $1`, service).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

// LoadState reads one service's checkpoint into target; returns false when
// no checkpoint exists (fresh database).
func (s *Store) LoadState(ctx context.Context, service string, target any) (bool, error) {
	var raw []byte
	err := s.DB.QueryRowContext(ctx, `SELECT data FROM store.service_state WHERE service = $1`, service).
		Scan(&raw)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return true, fmt.Errorf("decode %s state: %w", service, err)
	}
	return true, nil
}

// LoadFileRegistry returns (id, object_key, content_type, checksum, size,
// deleted) for every registered file, used by the storage service at boot.
type FileRow struct {
	Category    string
	OwnerID     uuid.UUID
	ProblemSlug string
	CreatedAt   time.Time
	ID          string
	ObjectKey   string
	ContentType string
	Checksum    sql.NullString
	Size        int64
	Deleted     bool
	Path        string
}

func (s *Store) LoadFileRegistry(ctx context.Context) (map[string]FileRow, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT id::text, COALESCE(object_key,''), COALESCE(content_type,'application/octet-stream'),
		       checksum_sha256, COALESCE(size_bytes,0), deleted_at IS NOT NULL, category, COALESCE(owner_id, '00000000-0000-0000-0000-000000000000'::uuid), problem_slug, created_at, path
		FROM storage.files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]FileRow{}
	for rows.Next() {
		var row FileRow
		if err := rows.Scan(&row.ID, &row.ObjectKey, &row.ContentType, &row.Checksum, &row.Size, &row.Deleted, &row.Category, &row.OwnerID, &row.ProblemSlug, &row.CreatedAt, &row.Path); err != nil {
			return nil, err
		}
		out[row.ID] = row
	}
	return out, rows.Err()
}

// EntityRecord is one durable entity row: the service namespace, the
// entity type and id within it, and the entity document.
type EntityRecord struct {
	Type string
	ID   string
	Data any
}

// EntityRow is one loaded entity: the document stays raw JSON; decoding is
// the owning service's job.
type EntityRow struct {
	Type string
	ID   string
	Raw  json.RawMessage
}

// SaveEntities upserts a batch of entity rows for one service in a single
// transaction.  Every value is a query parameter ($n placeholders) —
// identifiers never enter the SQL text.
func (s *Store) SaveEntities(ctx context.Context, service string, records []EntityRecord) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, record := range records {
		raw, err := json.Marshal(record.Data)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO state.entities (service, entity_type, entity_id, data, updated_at)
			VALUES ($1, $2, $3, $4, now())
			ON CONFLICT (service, entity_type, entity_id)
			  DO UPDATE SET data = EXCLUDED.data, updated_at = now()`,
			service, record.Type, record.ID, raw); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LoadEntities returns every entity row of one service (unordered).
func (s *Store) LoadEntities(ctx context.Context, service string) ([]EntityRow, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT entity_type, entity_id, data FROM state.entities WHERE service = $1`, service)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EntityRow{}
	for rows.Next() {
		var row EntityRow
		if err := rows.Scan(&row.Type, &row.ID, &row.Raw); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// MemStore is an in-memory Store substitute for tests (same checkpoint
// semantics without PostgreSQL).
type MemStore struct {
	docs     map[string][]byte
	entities map[string]map[string]json.RawMessage
}

func (m *MemStore) SaveState(_ context.Context, service string, payload any) error {
	if m.docs == nil {
		m.docs = map[string][]byte{}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	m.docs[service] = raw
	return nil
}

// SaveEntities stores entity rows in memory (tests).
func (m *MemStore) SaveEntities(_ context.Context, service string, records []EntityRecord) error {
	if m.entities == nil {
		m.entities = map[string]map[string]json.RawMessage{}
	}
	if m.entities[service] == nil {
		m.entities[service] = map[string]json.RawMessage{}
	}
	for _, record := range records {
		raw, err := json.Marshal(record.Data)
		if err != nil {
			return err
		}
		m.entities[service][record.Type+":"+record.ID] = raw
	}
	return nil
}

// LoadEntities returns entity rows in memory (tests).
func (m *MemStore) LoadEntities(_ context.Context, service string) ([]EntityRow, error) {
	out := []EntityRow{}
	for key, raw := range m.entities[service] {
		parts := strings.SplitN(key, ":", 2)
		if len(parts) != 2 {
			continue
		}
		out = append(out, EntityRow{Type: parts[0], ID: parts[1], Raw: raw})
	}
	return out, nil
}

func (m *MemStore) LoadStateInto(_ context.Context, service string, importer interface {
	ImportState(any) error
	ExportState() any
}) (bool, error) {
	raw, ok := m.docs[service]
	if !ok {
		return false, nil
	}
	sample := importer.ExportState()
	if sample == nil {
		return true, fmt.Errorf("service %s exports nil state", service)
	}
	concrete := reflect.ValueOf(sample).Type()
	if concrete.Kind() == reflect.Ptr {
		concrete = concrete.Elem()
	}
	fresh := reflect.New(concrete).Interface()
	if err := json.Unmarshal(raw, fresh); err != nil {
		return true, err
	}
	return true, importer.ImportState(fresh)
}

// SyncAuthUsers upserts the checkpointed user rows into the real auth.users
// table so relational foreign keys (storage.drives.owner_id, etc.) hold.
type AuthUserRow struct {
	ID              string
	Email           string
	DisplayName     string
	PreferredLocale string
	Role            string
	IsActive        bool
	DefaultCodeOpen bool
	PasswordHash    string
}

func (s *Store) SyncAuthUsers(ctx context.Context, users []AuthUserRow) error {
	for _, u := range users {
		// Username derives from the email local part: unique (emails are
		// unique) and immune to display-name length rules.
		username := u.Email
		if i := strings.IndexByte(username, '@'); i > 0 {
			username = username[:i]
		}
		_, err := s.DB.ExecContext(ctx, `
			INSERT INTO auth.users (id, email, username, display_name, password_hash, role, is_active, preferred_locale, default_code_open)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (id) DO UPDATE SET email = EXCLUDED.email,
			  display_name = EXCLUDED.display_name, role = EXCLUDED.role, is_active = EXCLUDED.is_active`,
			u.ID, u.Email, username, u.DisplayName, u.PasswordHash, u.Role, u.IsActive, u.PreferredLocale, u.DefaultCodeOpen)
		if err != nil {
			return err
		}
	}
	return nil
}
