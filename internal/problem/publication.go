package problem

import "github.com/google/uuid"

// revisionMetadata is stored beside the immutable revision, without changing
// the HTTP shape: tags, difficulty and languages remain on ProblemDetail.
type revisionMetadata struct {
	Meta      problemMeta       `json:"meta"`
	Languages []ProblemLanguage `json:"languages"`
}

func (p *storedProblem) metadataFor(revision Revision) *revisionMetadata { return revision.metadata }

func metadataOf(p *storedProblem) *revisionMetadata {
	return cloneMetadata(&revisionMetadata{Meta: p.meta, Languages: p.Languages})
}

func cloneMetadata(value *revisionMetadata) *revisionMetadata {
	if value == nil {
		return nil
	}
	next := *value
	next.Meta.TagNames = append([]string{}, value.Meta.TagNames...)
	next.Languages = append([]ProblemLanguage{}, value.Languages...)
	return &next
}

func applyRevisionMetadata(detail *ProblemDetail) {
	if metadata := detail.CurrentRevision.metadata; metadata != nil {
		detail.Tags = append(make([]string, 0, len(metadata.Meta.TagNames)), metadata.Meta.TagNames...)
		detail.Difficulty = metadata.Meta.Difficulty
		detail.MetaUpdatedBy = metadata.Meta.UpdatedBy
		detail.MetaUpdatedAt = metadata.Meta.UpdatedAt
		detail.Languages = append([]ProblemLanguage(nil), metadata.Languages...)
	}
}

// PublishedDetail selects the last explicitly published revision, including
// its language/options snapshot. Editing a newer draft cannot affect judging.
func PublishedDetail(detail ProblemDetail) (ProblemDetail, bool) {
	if detail.DeletedAt != nil {
		return ProblemDetail{}, false
	}
	var published Revision
	for _, revision := range append([]Revision{detail.CurrentRevision}, detail.Revisions...) {
		if revision.State == StateActive && revision.PublishedAt != nil &&
			(published.ID == uuid.Nil || revision.RevisionNo > published.RevisionNo) {
			published = revision
		}
	}
	if published.PublishedAt == nil {
		return ProblemDetail{}, false
	}
	detail.CurrentRevision = cloneRevision(published)
	detail.CurrentRevisionID = published.ID
	applyRevisionMetadata(&detail)
	return detail, true
}

func publishedRevisions(revisions []Revision) []Revision {
	published := make([]Revision, 0, len(revisions))
	for _, revision := range revisions {
		if revision.State == StateActive && revision.PublishedAt != nil {
			published = append(published, revision)
		}
	}
	return published
}

func (s *Service) readerRevisionLocked(actorID uuid.UUID, p *storedProblem) *storedProblem {
	if s.canLocked(actorID, p, PermissionEdit) {
		return p
	}
	var published *Revision
	for i := range p.revisions {
		revision := &p.revisions[i]
		if revision.State == StateActive && revision.PublishedAt != nil &&
			(published == nil || revision.RevisionNo > published.RevisionNo) {
			published = revision
		}
	}
	if published == nil {
		return nil
	}
	view := *p
	view.CurrentRevisionID = published.ID
	if metadata := p.metadataFor(*published); metadata != nil {
		view.meta = metadata.Meta
		view.Languages = metadata.Languages
	}
	return &view
}
