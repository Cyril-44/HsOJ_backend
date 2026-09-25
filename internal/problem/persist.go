package problem

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/google/uuid"
	"hsoj/internal/store"
)

// Entity-level persistence.  The problem service scales with the problem
// count (and every problem carries its own revision chain, draft history
// and grants), so instead of one whole-service checkpoint document it
// persists three entity kinds — catalog, problem, testdata — and only the
// entities a mutation actually touched.  markDirty runs under the same
// service lock as the mutation; TakeDirtyEntities swaps the set out.

type catalogDoc struct {
	Banks []Bank           `json:"banks"`
	Types []TypeDefinition `json:"types"`
	Tags  map[string]Tag   `json:"tags"`
	Order []string         `json:"typeOrder"`
}

const catalogID = "catalog"

// markDirty records an entity for the next checkpoint flush.  Callers hold
// the service lock.
func (s *Service) markDirty(kind, id string) {
	if s.dirtyEntities == nil {
		s.dirtyEntities = map[string]struct{}{}
	}
	s.dirtyEntities[kind+":"+id] = struct{}{}
}

// TakeDirtyEntities exports and clears the dirty set.
func (s *Service) TakeDirtyEntities() []store.EntityRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dirtyEntities) == 0 {
		return nil
	}
	records := make([]store.EntityRecord, 0, len(s.dirtyEntities))
	for key := range s.dirtyEntities {
		kind, id, _ := strings.Cut(key, ":")
		switch kind {
		case "problem":
			if p := s.problems[uuid.MustParse(id)]; p != nil {
				records = append(records, store.EntityRecord{Type: "problem", ID: id,
					Data: s.exportProblemLocked(p)})
			}
		case "testdata":
			if revision, ok := s.testdata[uuid.MustParse(id)]; ok {
				records = append(records, store.EntityRecord{Type: "testdata", ID: id, Data: revision})
			}
		case "catalog":
			records = append(records, store.EntityRecord{Type: "catalog", ID: catalogID,
				Data: s.exportCatalogLocked()})
		}
	}
	s.dirtyEntities = nil
	return records
}

// RequeueEntities re-marks records dirty after a failed flush so the next
// checkpoint retries them instead of silently dropping the update (the
// dirty set was already cleared by TakeDirtyEntities).
func (s *Service) RequeueEntities(records []store.EntityRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range records {
		s.markDirty(record.Type, record.ID)
	}
}

func (s *Service) exportCatalogLocked() catalogDoc {
	banks := make([]Bank, 0, len(s.banks))
	for _, bank := range s.banks {
		banks = append(banks, bank)
	}
	types := make([]TypeDefinition, 0, len(s.typeOrder))
	for _, code := range s.typeOrder {
		types = append(types, s.types[code])
	}
	tags := map[string]Tag{}
	for key, tag := range s.tagsByKey {
		tags[key] = tag
	}
	return catalogDoc{Banks: banks, Types: types, Tags: tags, Order: append([]string(nil), s.typeOrder...)}
}

type problemDoc struct {
	Problem      Problem       `json:"problem"`
	Revisions    []Revision    `json:"revisions"`
	Current      uuid.UUID     `json:"currentRevisionId"`
	Exposed      bool          `json:"isGloballyExposed"`
	Meta         problemMeta   `json:"meta"`
	DraftHistory []storedDraft `json:"draftHistory,omitempty"`
	Grants       []Grant       `json:"grants"`
}

func (s *Service) exportProblemLocked(p *storedProblem) problemDoc {
	return problemDoc{
		Problem: p.Problem, Revisions: cloneRevisionHistory(p.revisions),
		Current: p.CurrentRevisionID, Exposed: p.IsGloballyExposed,
		Meta: p.meta, DraftHistory: append([]storedDraft(nil), p.draftHistory...),
		Grants: append([]Grant(nil), p.grants...),
	}
}

// RestoreEntity decodes one durable row.  Row order across kinds is
// arbitrary; RestoreFinalize rebuilds the derived indexes.
func (s *Service) RestoreEntity(kind, id string, raw json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "catalog":
		var doc catalogDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			return err
		}
		s.banks = map[uuid.UUID]Bank{}
		s.banksBySlug = map[string]uuid.UUID{}
		for _, bank := range doc.Banks {
			s.banks[bank.ID] = bank
			s.banksBySlug[bank.Slug] = bank.ID
		}
		s.types = map[string]TypeDefinition{}
		for _, definition := range doc.Types {
			s.types[definition.Code] = definition
		}
		s.typeOrder = doc.Order
		s.tagsByKey = doc.Tags
		if s.tagsByKey == nil {
			s.tagsByKey = map[string]Tag{}
		}
	case "problem":
		var doc problemDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			return err
		}
		stored := &storedProblem{
			Problem: doc.Problem, revisions: cloneRevisionHistory(doc.Revisions),
			grants: doc.Grants, draftHistory: append([]storedDraft(nil), doc.DraftHistory...),
			meta: doc.Meta,
		}
		stored.CurrentRevisionID = doc.Current
		stored.IsGloballyExposed = doc.Exposed
		s.problems[stored.ID] = stored
		s.problemsBySlug[stored.Slug] = stored.ID
	case "testdata":
		var revision TestDataRevision
		if err := json.Unmarshal(raw, &revision); err != nil {
			return err
		}
		s.testdata[revision.ID] = revision
	}
	return nil
}

// RestoreFinalize rebuilds the problem→testdata index once every entity
// row is restored.
func (s *Service) RestoreFinalize() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.problemTestData = map[uuid.UUID][]uuid.UUID{}
	for id, revision := range s.testdata {
		if _, ok := s.problems[revision.ProblemID]; ok {
			s.problemTestData[revision.ProblemID] = append(s.problemTestData[revision.ProblemID], id)
		}
	}
	return nil
}

// persistOnce guards restore-time double marking (RestoreEntity must not
// dirty freshly loaded entities before TakeDirtyEntities first runs — a
// restart loop would rewrite everything once, which is harmless but
// wasteful).  Unused today; kept for symmetry with judge.
var _ sync.Mutex
