package problem

import "github.com/google/uuid"

// Snapshot/restore adapters for the problem service (banks, types, problems
// with revisions and grants, testdata with groups and cases).

type problemSnapshot struct {
	Banks    []Bank             `json:"banks"`
	Types    []TypeDefinition   `json:"types"`
	Problems []problemState     `json:"problems"`
	Testdata []testdataState    `json:"testdata"`
	Grants   map[string][]Grant `json:"grants"`
	Tags     map[string]Tag     `json:"tags,omitempty"`
}

type problemState struct {
	Problem      Problem       `json:"problem"`
	Revisions    []Revision    `json:"revisions"`
	Current      uuid.UUID     `json:"currentRevisionId"`
	Exposed      bool          `json:"isGloballyExposed"`
	DraftHistory []storedDraft `json:"draftHistory,omitempty"`
	Meta         problemMeta   `json:"meta,omitempty"`
}

type testdataState struct {
	ProblemRevisionID uuid.UUID          `json:"problemRevisionId"`
	Revisions         []TestDataRevision `json:"revisions"`
}

func (s *Service) ExportState() any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snapshot := problemSnapshot{Grants: map[string][]Grant{}}
	for _, bank := range s.banks {
		snapshot.Banks = append(snapshot.Banks, bank)
	}
	for _, code := range s.typeOrder {
		if definition, ok := s.types[code]; ok {
			snapshot.Types = append(snapshot.Types, definition)
		}
	}
	for _, p := range s.problems {
		snapshot.Problems = append(snapshot.Problems, problemState{
			Problem: p.Problem, Revisions: cloneRevisionHistory(p.revisions),
			Current: p.CurrentRevisionID, Exposed: p.IsGloballyExposed,
			DraftHistory: append([]storedDraft(nil), p.draftHistory...),
			Meta:         p.meta,
		})
		if len(p.grants) > 0 {
			snapshot.Grants[p.ID.String()] = append([]Grant(nil), p.grants...)
		}
	}
	if len(s.tagsByKey) > 0 {
		snapshot.Tags = map[string]Tag{}
		for key, tag := range s.tagsByKey {
			snapshot.Tags[key] = tag
		}
	}
	// Testdata is stored per problem revision; de-duplicate via problemTestData.
	emitted := map[uuid.UUID]bool{}
	for problemID, revisionIDs := range s.problemTestData {
		p := s.problems[problemID]
		if p == nil {
			continue
		}
		_ = p
		for _, revisionID := range revisionIDs {
			if emitted[revisionID] {
				continue
			}
			revision, ok := s.testdata[revisionID]
			if !ok {
				continue
			}
			emitted[revisionID] = true
			snapshot.Testdata = append(snapshot.Testdata, testdataState{
				ProblemRevisionID: revision.ProblemRevisionID,
				Revisions:         append([]TestDataRevision(nil), revision),
			})
		}
	}
	return snapshot
}

func (s *Service) ImportState(payload any) error {
	raw, ok := payload.(*problemSnapshot)
	if !ok {
		return ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.banks = map[uuid.UUID]Bank{}
	s.banksBySlug = map[string]uuid.UUID{}
	for _, bank := range raw.Banks {
		s.banks[bank.ID] = bank
		s.banksBySlug[bank.Slug] = bank.ID
	}
	s.types = map[string]TypeDefinition{}
	s.typeOrder = nil
	for _, definition := range raw.Types {
		s.types[definition.Code] = definition
		s.typeOrder = append(s.typeOrder, definition.Code)
	}
	s.problems = map[uuid.UUID]*storedProblem{}
	s.problemsBySlug = map[string]uuid.UUID{}
	for key, tag := range raw.Tags {
		s.tagsByKey[key] = tag
	}
	for _, state := range raw.Problems {
		stored := &storedProblem{
			Problem:      state.Problem,
			revisions:    cloneRevisionHistory(state.Revisions),
			grants:       raw.Grants[state.Problem.ID.String()],
			draftHistory: append([]storedDraft(nil), state.DraftHistory...),
			meta:         state.Meta,
		}
		stored.CurrentRevisionID = state.Current
		s.problems[stored.ID] = stored
		s.problemsBySlug[stored.Slug] = stored.ID
	}
	s.testdata = map[uuid.UUID]TestDataRevision{}
	s.problemTestData = map[uuid.UUID][]uuid.UUID{}
	s.tagsByKey = map[string]Tag{}
	for _, state := range raw.Testdata {
		for _, revision := range state.Revisions {
			s.testdata[revision.ID] = revision
		}
	}
	// Rebuild the problem -> testdata index from testdata problem_revision
	// links (revision.ProblemRevisionID -> problem owning that revision).
	for _, stored := range s.problems {
		for _, revision := range stored.revisions {
			for _, td := range s.testdata {
				if td.ProblemRevisionID == revision.ID {
					s.problemTestData[stored.ID] = append(s.problemTestData[stored.ID], td.ID)
				}
			}
		}
	}
	return nil
}

func cloneRevisionHistory(in []Revision) []Revision {
	out := make([]Revision, len(in))
	for i, r := range in {
		out[i] = cloneRevision(r)
	}
	return out
}
