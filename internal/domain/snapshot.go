package domain

import "github.com/google/uuid"

// Snapshot/restore adapters: the domain service (teams, membership,
// blacklists, join requests, permission overrides, contests, participants)
// checkpoints as one JSON document into store.service_state.

type domainSnapshot struct {
	Domains         []Domain                              `json:"domains"`
	Members         map[string]map[string]Role            `json:"members"`
	Blacklists      map[string][]BlacklistEntry           `json:"blacklists"`
	Invites         map[string][]string                   `json:"invites"`
	JoinRequests    []JoinRequest                         `json:"joinRequests"`
	GlobalOverrides map[string]Override                   `json:"globalOverrides"`
	DomainOverrides map[string]map[string]Override        `json:"domainOverrides"`
	Contests        []Contest                             `json:"contests"`
	Participants    map[string]map[string]ParticipantRole `json:"participants"`
	Submissions     map[string][]ContestSubmission        `json:"submissionFeed"`
}

func key(m map[uuid.UUID]struct{}) []string {
	out := make([]string, 0, len(m))
	for id := range m {
		out = append(out, id.String())
	}
	return out
}

// TakeDirtyDoc returns the whole-service document when anything changed
// since the last swap.
func (s *Service) TakeDirtyDoc() (any, bool) {
	if !s.mu.SwapDirty() {
		return nil, false
	}
	return s.ExportState(), true
}

func (s *Service) ExportState() any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snapshot := domainSnapshot{
		Members: map[string]map[string]Role{}, Blacklists: map[string][]BlacklistEntry{},
		Invites: map[string][]string{}, GlobalOverrides: map[string]Override{},
		DomainOverrides: map[string]map[string]Override{}, Participants: map[string]map[string]ParticipantRole{},
		Submissions: map[string][]ContestSubmission{},
	}
	for _, d := range s.domains {
		snapshot.Domains = append(snapshot.Domains, *d)
	}
	for domainID, members := range s.members {
		inner := map[string]Role{}
		for userID, role := range members {
			inner[userID.String()] = role
		}
		snapshot.Members[domainID.String()] = inner
	}
	for domainID, entries := range s.blacklists {
		for _, entry := range entries {
			snapshot.Blacklists[domainID.String()] = append(snapshot.Blacklists[domainID.String()], entry)
		}
	}
	for domainID, tokens := range s.invites {
		for token := range tokens {
			snapshot.Invites[domainID.String()] = append(snapshot.Invites[domainID.String()], token)
		}
	}
	for _, requests := range s.joinRequests {
		for _, request := range requests {
			snapshot.JoinRequests = append(snapshot.JoinRequests, *request)
		}
	}
	for userID, override := range s.globalOverrides {
		snapshot.GlobalOverrides[userID.String()] = override
	}
	for domainID, overrides := range s.domainOverrides {
		inner := map[string]Override{}
		for userID, override := range overrides {
			inner[userID.String()] = override
		}
		snapshot.DomainOverrides[domainID.String()] = inner
	}
	for _, c := range s.contests {
		snapshot.Contests = append(snapshot.Contests, *c)
	}
	for contestID, participants := range s.participants {
		inner := map[string]ParticipantRole{}
		for userID, role := range participants {
			inner[userID.String()] = role
		}
		snapshot.Participants[contestID.String()] = inner
	}
	return snapshot
}

func (s *Service) ImportState(payload any) error {
	raw, ok := payload.(*domainSnapshot)
	if !ok {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.domains = map[uuid.UUID]*Domain{}
	for i := range raw.Domains {
		d := raw.Domains[i]
		s.domains[d.ID] = &d
	}
	s.members = map[uuid.UUID]map[uuid.UUID]Role{}
	for domainID, members := range raw.Members {
		parsed, err := uuid.Parse(domainID)
		if err != nil {
			continue
		}
		inner := map[uuid.UUID]Role{}
		for userID, role := range members {
			if id, err := uuid.Parse(userID); err == nil {
				inner[id] = role
			}
		}
		s.members[parsed] = inner
	}
	s.blacklists = map[uuid.UUID]map[uuid.UUID]BlacklistEntry{}
	for domainID, entries := range raw.Blacklists {
		parsed, err := uuid.Parse(domainID)
		if err != nil {
			continue
		}
		inner := map[uuid.UUID]BlacklistEntry{}
		for _, entry := range entries {
			inner[entry.UserID] = entry
		}
		s.blacklists[parsed] = inner
	}
	s.invites = map[uuid.UUID]map[string]struct{}{}
	for domainID, tokens := range raw.Invites {
		parsed, err := uuid.Parse(domainID)
		if err != nil {
			continue
		}
		inner := map[string]struct{}{}
		for _, token := range tokens {
			inner[token] = struct{}{}
		}
		s.invites[parsed] = inner
	}
	s.joinRequests = map[uuid.UUID]map[uuid.UUID]*JoinRequest{}
	for _, request := range raw.JoinRequests {
		if s.joinRequests[request.DomainID] == nil {
			s.joinRequests[request.DomainID] = map[uuid.UUID]*JoinRequest{}
		}
		copy := request
		s.joinRequests[request.DomainID][request.UserID] = &copy
	}
	s.globalOverrides = map[uuid.UUID]Override{}
	for userID, override := range raw.GlobalOverrides {
		if id, err := uuid.Parse(userID); err == nil {
			s.globalOverrides[id] = override
		}
	}
	s.domainOverrides = map[uuid.UUID]map[uuid.UUID]Override{}
	for domainID, overrides := range raw.DomainOverrides {
		parsed, err := uuid.Parse(domainID)
		if err != nil {
			continue
		}
		inner := map[uuid.UUID]Override{}
		for userID, override := range overrides {
			if id, err := uuid.Parse(userID); err == nil {
				inner[id] = override
			}
		}
		s.domainOverrides[parsed] = inner
	}
	s.contests = map[uuid.UUID]*Contest{}
	s.bySlug = map[string]uuid.UUID{}
	for i := range raw.Contests {
		c := raw.Contests[i]
		s.contests[c.ID] = &c
		if c.Slug != "" {
			s.bySlug[c.Slug] = c.ID
		}
	}
	s.participants = map[uuid.UUID]map[uuid.UUID]ParticipantRole{}
	for contestID, participants := range raw.Participants {
		parsed, err := uuid.Parse(contestID)
		if err != nil {
			continue
		}
		inner := map[uuid.UUID]ParticipantRole{}
		for userID, role := range participants {
			if id, err := uuid.Parse(userID); err == nil {
				inner[id] = role
			}
		}
		s.participants[parsed] = inner
	}
	return nil
}
