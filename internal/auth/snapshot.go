package auth

import "github.com/google/uuid"

// Snapshot/restore adapters: the full service state (accounts, sessions,
// teams, captcha log) is exported as one JSON document for the durable
// store.service_state checkpoint.  Sessions are skipped — refresh tokens
// rotate constantly and surviving restarts is not worth the churn; users
// simply log in again.

type accountSnapshot struct {
	Email     string            `json:"email"`
	User      User              `json:"user"`
	Hash      []byte            `json:"hash"`
	Profile   PublicProfile     `json:"profile"`
	Revisions []ProfileRevision `json:"revisions"`
}

type authSnapshot struct {
	Accounts    []accountSnapshot     `json:"accounts"`
	Teams       map[string][]string   `json:"teams"`
	TeamDetails map[string]Team       `json:"teamDetails"`
	CaptchaLog  []CaptchaVerification `json:"captchaLog,omitempty"`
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
	out := authSnapshot{
		Teams: map[string][]string{}, TeamDetails: map[string]Team{},
	}
	for _, acc := range s.users {
		out.Accounts = append(out.Accounts, accountSnapshot{
			Email: acc.user.Email, User: acc.user, Hash: acc.hash,
			Profile: acc.profile, Revisions: acc.revisions,
		})
	}
	for id, members := range s.teams {
		list := make([]string, 0, len(members))
		for userID := range members {
			list = append(list, userID.String())
		}
		out.Teams[id.String()] = list
	}
	for id, team := range s.teamDetails {
		out.TeamDetails[id.String()] = team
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
	s.teams = map[uuid.UUID]map[uuid.UUID]struct{}{}
	for id, members := range raw.Teams {
		teamID, err := uuid.Parse(id)
		if err != nil {
			continue
		}
		set := map[uuid.UUID]struct{}{}
		for _, userID := range members {
			if parsed, err := uuid.Parse(userID); err == nil {
				set[parsed] = struct{}{}
			}
		}
		s.teams[teamID] = set
	}
	s.teamDetails = map[uuid.UUID]Team{}
	for id, team := range raw.TeamDetails {
		if parsed, err := uuid.Parse(id); err == nil {
			s.teamDetails[parsed] = team
		}
	}
	s.captchaVerifications = raw.CaptchaLog
	s.refresh = map[string]uuid.UUID{}
	return nil
}
