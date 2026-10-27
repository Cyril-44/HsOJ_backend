package auth

import (
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Login settings are immutable database revisions. Restoring
// settings appends a revision; existing cookies expire on their original date.
var ErrSettingsConflict = errors.New("authentication settings revision conflict")
var ErrRegistrationClosed = errors.New("registration is closed")

type LoginSettingsInput struct {
	ExpectedRevision    int    `json:"expectedRevision"`
	PersistenceDays     int    `json:"persistenceDays"`
	RegistrationEnabled bool   `json:"registrationEnabled"`
	Reason              string `json:"reason"`
}

type LoginSettingsRevision struct {
	RegistrationEnabled bool      `json:"registrationEnabled"`
	ID                  uuid.UUID `json:"id"`
	RevisionNo          int       `json:"revisionNo"`
	PersistenceDays     int       `json:"persistenceDays"`
	ChangedBy           uuid.UUID `json:"changedBy"`
	Reason              string    `json:"reason"`
	CreatedAt           time.Time `json:"createdAt"`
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
			RegistrationEnabled: true, Reason: "initial configuration", CreatedAt: time.Now().UTC(),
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

func (s *Service) UpdateLoginSettings(actor uuid.UUID, input LoginSettingsInput) (LoginSettingsRevision, error) {
	if s.db != nil {
		return s.sqlUpdateSettings(actor, input)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateLoginSettingsLocked(actor, input)
}

func (s *Service) updateLoginSettingsLocked(actor uuid.UUID, input LoginSettingsInput) (LoginSettingsRevision, error) {
	acc := s.accountByIDLocked(actor)
	if acc == nil || !acc.user.IsActive || acc.user.Role != "admin" {
		return LoginSettingsRevision{}, ErrUnauthorized
	}
	if !(input.PersistenceDays > 0 && input.PersistenceDays <= 3650) || strings.TrimSpace(input.Reason) == "" || !validRevisionReason(input.Reason) {
		return LoginSettingsRevision{}, ErrInvalidProfile
	}
	s.initLoginSettingsLocked()
	if s.loginSettings[len(s.loginSettings)-1].RevisionNo != input.ExpectedRevision {
		return LoginSettingsRevision{}, ErrSettingsConflict
	}
	revision := LoginSettingsRevision{
		ID: uuid.New(), RevisionNo: len(s.loginSettings) + 1, PersistenceDays: input.PersistenceDays,
		RegistrationEnabled: input.RegistrationEnabled,
		ChangedBy:           actor, Reason: strings.TrimSpace(input.Reason), CreatedAt: time.Now().UTC(),
	}
	s.refreshTTL = time.Duration(input.PersistenceDays) * 24 * time.Hour
	s.loginSettings = append(s.loginSettings, revision)
	return revision, nil
}

func (s *Service) RestoreLoginSettings(actor, revisionID uuid.UUID, expected int, reason string) (LoginSettingsRevision, error) {
	if s.db != nil {
		for _, revision := range s.sqlSettingsHistory() {
			if revision.ID == revisionID {
				return s.sqlUpdateSettings(actor, LoginSettingsInput{expected, revision.PersistenceDays, revision.RegistrationEnabled, reason})
			}
		}
		return LoginSettingsRevision{}, ErrInvalidProfile
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, revision := range s.loginSettings {
		if revision.ID == revisionID {
			return s.updateLoginSettingsLocked(actor, LoginSettingsInput{expected, revision.PersistenceDays, revision.RegistrationEnabled, reason})
		}
	}
	return LoginSettingsRevision{}, ErrInvalidProfile
}

func (s *Service) RegistrationEnabled() bool { return s.LoginSettings().RegistrationEnabled }
