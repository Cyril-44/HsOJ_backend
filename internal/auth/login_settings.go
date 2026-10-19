package auth

import (
	"strings"
	"time"

	"github.com/google/uuid"
)

// Login settings are immutable database revisions. Restoring
// settings appends a revision; existing cookies expire on their original date.
type LoginSettingsRevision struct {
	ID              uuid.UUID `json:"id"`
	RevisionNo      int       `json:"revisionNo"`
	PersistenceDays int       `json:"persistenceDays"`
	ChangedBy       uuid.UUID `json:"changedBy"`
	Reason          string    `json:"reason"`
	CreatedAt       time.Time `json:"createdAt"`
}

func (s *Service) RefreshTTL() time.Duration {
	if s.db != nil {
		return time.Duration(s.LoginSettings().PersistenceDays) * 24 * time.Hour
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.refreshTTL
}

func (s *Service) LoginSettings() LoginSettingsRevision {
	if s.db != nil {
		return s.sqlCurrentSettings()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLoginSettingsLocked()
	return s.loginSettings[len(s.loginSettings)-1]
}

func (s *Service) initLoginSettingsLocked() {
	if len(s.loginSettings) == 0 {
		s.loginSettings = []LoginSettingsRevision{{
			ID: uuid.New(), RevisionNo: 1, PersistenceDays: int(s.refreshTTL / (24 * time.Hour)),
			Reason: "initial configuration", CreatedAt: time.Now().UTC(),
		}}
	}
}

func (s *Service) LoginSettingsHistory() []LoginSettingsRevision {
	if s.db != nil {
		return s.sqlSettingsHistory()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLoginSettingsLocked()
	out := make([]LoginSettingsRevision, len(s.loginSettings))
	for i, revision := range s.loginSettings {
		out[len(out)-1-i] = revision
	}
	return out
}

func (s *Service) UpdateLoginSettings(actor uuid.UUID, days int, reason string) (LoginSettingsRevision, error) {
	if s.db != nil {
		return s.sqlUpdateSettings(actor, days, reason)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateLoginSettingsLocked(actor, days, reason)
}

func (s *Service) updateLoginSettingsLocked(actor uuid.UUID, days int, reason string) (LoginSettingsRevision, error) {
	acc := s.accountByIDLocked(actor)
	if acc == nil || !acc.user.IsActive || acc.user.Role != "admin" {
		return LoginSettingsRevision{}, ErrUnauthorized
	}
	if !(days > 0 && days <= 3650) || strings.TrimSpace(reason) == "" || !validRevisionReason(reason) {
		return LoginSettingsRevision{}, ErrInvalidProfile
	}
	s.initLoginSettingsLocked()
	revision := LoginSettingsRevision{
		ID: uuid.New(), RevisionNo: len(s.loginSettings) + 1, PersistenceDays: days,
		ChangedBy: actor, Reason: strings.TrimSpace(reason), CreatedAt: time.Now().UTC(),
	}
	s.refreshTTL = time.Duration(days) * 24 * time.Hour
	s.loginSettings = append(s.loginSettings, revision)
	return revision, nil
}

func (s *Service) RestoreLoginSettings(actor, revisionID uuid.UUID, reason string) (LoginSettingsRevision, error) {
	if s.db != nil {
		for _, revision := range s.sqlSettingsHistory() {
			if revision.ID == revisionID {
				return s.sqlUpdateSettings(actor, revision.PersistenceDays, reason)
			}
		}
		return LoginSettingsRevision{}, ErrInvalidProfile
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, revision := range s.loginSettings {
		if revision.ID == revisionID {
			return s.updateLoginSettingsLocked(actor, revision.PersistenceDays, reason)
		}
	}
	return LoginSettingsRevision{}, ErrInvalidProfile
}
