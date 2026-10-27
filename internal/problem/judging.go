package problem

import "github.com/google/uuid"

// PublishedInputs reads configuration and testdata in one database snapshot.
// Callers must never join two independently read publication pointers.
func (s *Service) PublishedInputs(actor uuid.UUID, slug string) (ProblemDetail, TestDataRevision, error) {
	return s.publishedInputs(actor, slug, false)
}

// SystemPublishedInputs is reserved for a previously authorized contest entry.
func (s *Service) SystemPublishedInputs(slug string) (ProblemDetail, TestDataRevision, error) {
	return s.publishedInputs(uuid.Nil, slug, true)
}

func (s *Service) publishedInputs(actor uuid.UUID, slug string, system bool) (ProblemDetail, TestDataRevision, error) {
	if s.db != nil {
		var detail ProblemDetail
		var data TestDataRevision
		err := s.runDatabase(slug, actor, false, "PublishedInputs", "", func(rows *Service) error {
			var err error
			detail, data, err = rows.publishedInputs(actor, slug, system)
			return err
		})
		return detail, data, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.problemBySlugLocked(slug)
	if p == nil || p.DeletedAt != nil || !system && !s.canReadLocked(actor, p) {
		return ProblemDetail{}, TestDataRevision{}, ErrNotFound
	}
	detail := s.detailLocked(p)
	data, _ := s.latestPublishedTestdataLocked(p.ID)
	return detail, data, nil
}
