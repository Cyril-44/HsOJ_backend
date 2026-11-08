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
)

var ErrInvalid = errors.New("invalid recaptcha settings")
var ErrConflict = errors.New("settings changed; reload before saving")
var ErrNotFound = errors.New("settings revision not found")

type Revision struct {
	ID         uuid.UUID       `json:"id"`
	RevisionNo int             `json:"revisionNo"`
	Enabled    map[string]bool `json:"enabled"`
	ChangedBy  uuid.UUID       `json:"changedBy"`
	Reason     string          `json:"reason"`
	CreatedAt  time.Time       `json:"createdAt"`
}
type Service struct {
	db       *sql.DB
	mu       sync.Mutex
	fixtures []Revision
}

func New(db *sql.DB) *Service { return &Service{db: db} }
func Initial() Revision       { return Revision{Enabled: Defaults(), Reason: "initial configuration"} }
func readRevision(row interface{ Scan(...any) error }) (Revision, error) {
	var r Revision
	var raw []byte
	err := row.Scan(&r.ID, &r.RevisionNo, &raw, &r.ChangedBy, &r.Reason, &r.CreatedAt)
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(raw, &r.Enabled)
	return r, err
}

// normalizeEnabled projects persisted revisions onto the current server-owned
// catalog. Missing operations inherit their defaults; retired operation IDs no
// longer participate in policy writes or restore operations.
func normalizeEnabled(enabled map[string]bool) map[string]bool {
	defaults := Defaults()
	normalized := make(map[string]bool, len(defaults))
	for id, fallback := range defaults {
		value, ok := enabled[id]
		if !ok {
			value = fallback
		}
		normalized[id] = value
	}
	return normalized
}

const columns = `id,revision_no,enabled,changed_by,reason,created_at`

func (s *Service) Current(ctx context.Context) (Revision, error) {
	if s.db != nil {
		r, err := readRevision(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM auth.recaptcha_settings ORDER BY revision_no DESC LIMIT 1`))
		if err == sql.ErrNoRows {
			return Initial(), nil
		}
		if err == nil {
			r.Enabled = normalizeEnabled(r.Enabled)
		}
		return r, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.fixtures) == 0 {
		return Initial(), nil
	}
	r := copyRevision(s.fixtures[len(s.fixtures)-1])
	r.Enabled = normalizeEnabled(r.Enabled)
	return r, nil
}
func copyRevision(r Revision) Revision {
	m := map[string]bool{}
	for k, v := range r.Enabled {
		m[k] = v
	}
	r.Enabled = m
	return r
}
func (s *Service) History(ctx context.Context) ([]Revision, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		out := []Revision{}
		for i := len(s.fixtures) - 1; i >= 0; i-- {
			out = append(out, copyRevision(s.fixtures[i]))
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM auth.recaptcha_settings ORDER BY revision_no DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Revision{}
	for rows.Next() {
		r, err := readRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Service) Update(ctx context.Context, actor uuid.UUID, enabled map[string]bool, base int, reason string, restoreID *uuid.UUID) (Revision, error) {
	if strings.TrimSpace(reason) == "" || len(reason) > 2048 {
		return Revision{}, ErrInvalid
	}
	if restoreID == nil {
		d := Defaults()
		if len(enabled) != len(d) {
			return Revision{}, ErrInvalid
		}
		for k := range enabled {
			if _, ok := d[k]; !ok {
				return Revision{}, ErrInvalid
			}
		}
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if base != len(s.fixtures) {
			return Revision{}, ErrConflict
		}
		if restoreID != nil {
			found := false
			for _, r := range s.fixtures {
				if r.ID == *restoreID {
					enabled = normalizeEnabled(r.Enabled)
					found = true
					break
				}
			}
			if !found {
				return Revision{}, ErrNotFound
			}
		}
		if len(s.fixtures) == 0 {
			initial := Initial()
			initial.ID = uuid.New()
			initial.RevisionNo = 1
			initial.CreatedAt = time.Now().UTC()
			s.fixtures = append(s.fixtures, initial)
			base = 1
		}
		r := copyRevision(Revision{uuid.New(), base + 1, enabled, actor, strings.TrimSpace(reason), time.Now().UTC()})
		s.fixtures = append(s.fixtures, r)
		return copyRevision(r), nil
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
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0) FROM auth.recaptcha_settings`).Scan(&current); err != nil {
		return Revision{}, err
	}
	if base != current {
		return Revision{}, ErrConflict
	}
	action := "recaptcha_settings_update"
	if restoreID != nil {
		old, err := readRevision(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM auth.recaptcha_settings WHERE id=$1`, *restoreID))
		if err == sql.ErrNoRows {
			return Revision{}, ErrNotFound
		}
		if err != nil {
			return Revision{}, err
		}
		enabled = old.Enabled
		enabled = normalizeEnabled(enabled)
		action = "recaptcha_settings_restore"
	}
	if current == 0 {
		initial := Initial()
		raw, _ := json.Marshal(initial.Enabled)
		if _, err = tx.ExecContext(ctx, `INSERT INTO auth.recaptcha_settings(`+columns+`) VALUES($1,1,$2,$3,$4,$5)`, uuid.New(), raw, uuid.Nil, initial.Reason, time.Now().UTC()); err != nil {
			return Revision{}, err
		}
		current = 1
	}
	r := Revision{uuid.New(), current + 1, enabled, actor, strings.TrimSpace(reason), time.Now().UTC()}
	raw, err := json.Marshal(enabled)
	if err != nil {
		return Revision{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO auth.recaptcha_settings(`+columns+`) VALUES($1,$2,$3,$4,$5,$6)`, r.ID, r.RevisionNo, raw, actor, r.Reason, r.CreatedAt); err != nil {
		return Revision{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail) VALUES($1,'admin',$2,$3,'recaptcha_settings',$4,'reCAPTCHA verification policy',$5,jsonb_build_object('revisionNo',$6::int))`, uuid.New(), action, actor, r.ID.String(), r.Reason, r.RevisionNo); err != nil {
		return Revision{}, err
	}
	return r, tx.Commit()
}
