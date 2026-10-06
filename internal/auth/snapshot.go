package auth

import (
	"time"

	"github.com/google/uuid"
)

// Snapshot/restore adapters: the full service state (accounts, sessions,
// captcha log) is exported as one JSON document for the durable
// store.service_state checkpoint.  Refresh sessions ARE persisted (keyed by
// token sha256, never the raw token): an API restart must not log every
// user out.  The rotate-grace map rides along so in-flight rotations
// survive restarts too.

type accountSnapshot struct {
	Email     string            `json:"email"`
	User      User              `json:"user"`
	Hash      []byte            `json:"hash"`
	Profile   PublicProfile     `json:"profile"`
	Revisions []ProfileRevision `json:"revisions"`
}

type sessionSnapshot struct {
	Refresh map[string]uuid.UUID       `json:"refresh,omitempty"`
	Rotated map[string]rotatedSnapshot `json:"rotated,omitempty"`
}

type rotatedSnapshot struct {
	User    uuid.UUID `json:"user"`
	Next    string    `json:"next"`
	Expires time.Time `json:"expires"`
}

type authSnapshot struct {
	Accounts   []accountSnapshot     `json:"accounts"`
	Sessions   sessionSnapshot       `json:"sessions,omitempty"`
	CaptchaLog []CaptchaVerification `json:"captchaLog,omitempty"`
}

// TakeDirtyDoc returns the whole-service document when anything changed
// since the last swap.
func (s *Service) TakeDirtyDoc() (any, bool) {
	if !s.mu.SwapDirty() {
		return nil, false
	}
	return s.ExportState(), true
}

// ExportState returns the durable document.
func (s *Service) ExportState() any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := authSnapshot{}
	for _, acc := range s.users {
		out.Accounts = append(out.Accounts, accountSnapshot{
			Email: acc.user.Email, User: acc.user, Hash: acc.hash,
			Profile: acc.profile, Revisions: acc.revisions,
		})
	}
	if len(s.refresh) > 0 {
		out.Sessions.Refresh = make(map[string]uuid.UUID, len(s.refresh))
		for key, id := range s.refresh {
			out.Sessions.Refresh[key] = id
		}
	}
	if len(s.rotated) > 0 {
		out.Sessions.Rotated = make(map[string]rotatedSnapshot, len(s.rotated))
		now := time.Now().UTC()
		for key, entry := range s.rotated {
			if now.After(entry.expires) {
				continue
			}
			out.Sessions.Rotated[key] = rotatedSnapshot{User: entry.user, Next: entry.next, Expires: entry.expires}
		}
	}
	if len(s.captchaVerifications) > 1000 {
		out.CaptchaLog = s.captchaVerifications[len(s.captchaVerifications)-1000:]
	} else {
		out.CaptchaLog = s.captchaVerifications
	}
	return &out
}

// ImportState restores from the durable document.
func (s *Service) ImportState(payload any) error {
	raw, ok := payload.(*authSnapshot)
	if !ok {
		return ErrInvalidProfile
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users = map[string]*account{}
	for _, acc := range raw.Accounts {
		s.users[acc.Email] = &account{
			user: acc.User, hash: acc.Hash, profile: acc.Profile,
			revisions: acc.Revisions,
		}
	}
	s.captchaVerifications = raw.CaptchaLog
	s.refresh = map[string]uuid.UUID{}
	for key, id := range raw.Sessions.Refresh {
		s.refresh[key] = id
	}
	s.rotated = map[string]rotatedToken{}
	for key, entry := range raw.Sessions.Rotated {
		s.rotated[key] = rotatedToken{user: entry.User, next: entry.Next, expires: entry.Expires}
	}
	return nil
}
