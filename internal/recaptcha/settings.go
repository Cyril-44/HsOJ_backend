package recaptcha

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	contract "hsoj/api"
)

var ErrInvalid = errors.New("invalid recaptcha settings")
var ErrConflict = errors.New("settings changed; reload before saving")

type Revision struct {
	ID         uuid.UUID       `json:"id"`
	RevisionNo int             `json:"revisionNo"`
	Enabled    map[string]bool `json:"enabled"`
	ChangedBy  uuid.UUID       `json:"changedBy"`
	Reason     string          `json:"reason"`
	CreatedAt  time.Time       `json:"createdAt"`
}
type Service struct {
	db      *sql.DB
	mu      sync.Mutex
	current Revision
}

func New(db *sql.DB) *Service { return &Service{db: db} }

func operationDefaults() map[string]bool {
	defaults := map[string]bool{}
	for _, operation := range contract.Catalog() {
		if operation.Captcha != nil {
			defaults[operation.OperationID] = operation.Captcha.DefaultEnabled
		}
	}
	return defaults
}

func Defaults() map[string]bool { return operationDefaults() }

func Initial() Revision {
	return Revision{ID: uuid.New(), RevisionNo: 1, Enabled: operationDefaults(), ChangedBy: uuid.Nil, Reason: "initial configuration", CreatedAt: time.Now().UTC()}
}

// normalizeEnabled accepts the old regex-catalog keys during deployment
// migration and projects them onto stable operation IDs. New writes only
// contain operation IDs.
func normalizeEnabled(enabled map[string]bool) map[string]bool {
	defaults := operationDefaults()
	normalized := make(map[string]bool, len(defaults))
	for _, operation := range contract.Catalog() {
		if operation.Captcha == nil {
			continue
		}
		value, ok := enabled[operation.OperationID]
		if !ok && operation.LegacyCaptchaID != "" {
			value, ok = enabled[operation.LegacyCaptchaID]
		}
		if !ok {
			value = defaults[operation.OperationID]
		}
		normalized[operation.OperationID] = value
	}
	return normalized
}

const columns = `id,revision_no,enabled,changed_by,reason,created_at`

func readRevision(row interface{ Scan(...any) error }) (Revision, error) {
	var revision Revision
	var raw []byte
	err := row.Scan(&revision.ID, &revision.RevisionNo, &raw, &revision.ChangedBy, &revision.Reason, &revision.CreatedAt)
	if err != nil {
		return revision, err
	}
	err = json.Unmarshal(raw, &revision.Enabled)
	if err == nil {
		revision.Enabled = normalizeEnabled(revision.Enabled)
	}
	return revision, err
}

func (s *Service) Current(ctx context.Context) (Revision, error) {
	if s.db != nil {
		revision, err := readRevision(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM auth.recaptcha_settings LIMIT 1`))
		if err == sql.ErrNoRows {
			initial := Initial()
			raw, marshalErr := json.Marshal(initial.Enabled)
			if marshalErr != nil {
				return Revision{}, marshalErr
			}
			_, insertErr := s.db.ExecContext(ctx, `INSERT INTO auth.recaptcha_settings(`+columns+`) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(singleton) DO NOTHING`, initial.ID, initial.RevisionNo, raw, initial.ChangedBy, initial.Reason, initial.CreatedAt)
			if insertErr != nil {
				return Revision{}, insertErr
			}
			return readRevision(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM auth.recaptcha_settings LIMIT 1`))
		}
		return revision, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current.RevisionNo == 0 {
		s.current = Initial()
	}
	return copyRevision(s.current), nil
}

func copyRevision(revision Revision) Revision {
	revision.Enabled = normalizeEnabled(revision.Enabled)
	return revision
}

func validateEnabled(enabled map[string]bool) bool {
	defaults := operationDefaults()
	if len(enabled) != len(defaults) {
		return false
	}
	for id := range enabled {
		if _, ok := defaults[id]; !ok {
			return false
		}
	}
	return true
}

// Update changes the singleton policy row after comparing the caller's base
// revision. The revision number is monotonic; prior values are retained only
// in audit events where configured, not as a settings history table.
func (s *Service) Update(ctx context.Context, actor uuid.UUID, enabled map[string]bool, base int, reason string) (Revision, error) {
	if strings.TrimSpace(reason) == "" || len(reason) > 2048 || !validateEnabled(enabled) {
		return Revision{}, ErrInvalid
	}
	enabled = normalizeEnabled(enabled)
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.current.RevisionNo == 0 {
			s.current = Initial()
		}
		current := s.current.RevisionNo
		if current != base {
			return Revision{}, ErrConflict
		}
		revision := Revision{ID: uuid.New(), RevisionNo: current + 1, Enabled: enabled, ChangedBy: actor, Reason: strings.TrimSpace(reason), CreatedAt: time.Now().UTC()}
		s.current = copyRevision(revision)
		return revision, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Revision{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(742104)`); err != nil {
		return Revision{}, err
	}
	var current int
	err = tx.QueryRowContext(ctx, `SELECT revision_no FROM auth.recaptcha_settings LIMIT 1 FOR UPDATE`).Scan(&current)
	if err == sql.ErrNoRows {
		initial := Initial()
		initialJSON, marshalErr := json.Marshal(initial.Enabled)
		if marshalErr != nil {
			return Revision{}, marshalErr
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO auth.recaptcha_settings(`+columns+`) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(singleton) DO NOTHING`, initial.ID, initial.RevisionNo, initialJSON, initial.ChangedBy, initial.Reason, initial.CreatedAt); err != nil {
			return Revision{}, err
		}
		if err = tx.QueryRowContext(ctx, `SELECT revision_no FROM auth.recaptcha_settings LIMIT 1 FOR UPDATE`).Scan(&current); err != nil {
			return Revision{}, err
		}
	} else if err != nil {
		return Revision{}, err
	}
	if current != base {
		return Revision{}, ErrConflict
	}
	revision := Revision{ID: uuid.New(), RevisionNo: current + 1, Enabled: enabled, ChangedBy: actor, Reason: strings.TrimSpace(reason), CreatedAt: time.Now().UTC()}
	raw, err := json.Marshal(enabled)
	if err != nil {
		return Revision{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE auth.recaptcha_settings SET id=$1,revision_no=$2,enabled=$3,changed_by=$4,reason=$5,created_at=$6`, revision.ID, revision.RevisionNo, raw, actor, revision.Reason, revision.CreatedAt)
	if err != nil {
		return Revision{}, err
	}
	if err = tx.Commit(); err != nil {
		return Revision{}, err
	}
	return revision, nil
}
