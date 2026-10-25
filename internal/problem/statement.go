package problem

import (
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// StatementSample keeps input/output verbatim, including empty strings and
// trailing newlines. Pointers distinguish an empty value from a missing field.
type StatementSample struct {
	Input       *string `json:"input"`
	Output      *string `json:"output"`
	Explanation string  `json:"explanation,omitempty"`
}

// StatementSection's position in the slice is its rendering order.
type StatementSection struct {
	Type      string           `json:"type"`
	Title     string           `json:"title,omitempty"`
	Markdown  string           `json:"markdown,omitempty"`
	PDFFileID *uuid.UUID       `json:"pdfFileId,omitempty"`
	Sample    *StatementSample `json:"sample,omitempty"`
}

// SetStatementPDFValidator connects the problem model to the assets registry.
// The callback runs under the problem lock and must not call back into it.
func (s *Service) SetStatementPDFValidator(validate func(uuid.UUID) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statementPDFValidator = validate
}

func (s *Service) normalizeBranches(in []LocalizedContent) ([]LocalizedContent, error) {
	out := make([]LocalizedContent, 0, len(in))
	seen := map[string]bool{}
	for _, content := range cloneBranches(in) {
		content.Title = strings.TrimSpace(content.Title)
		if content.Title == "" {
			return nil, ErrInvalidInput
		}
		content.Branch = strings.TrimSpace(content.Branch)
		content.Language = canonicalLocale(content.Language)
		if !validBranch(content.Branch) || !validLanguage(content.Language) ||
			utf8.RuneCountInString(content.Title) > 255 || seen[content.Branch] {
			return nil, ErrInvalidInput
		}
		seen[content.Branch] = true
		if err := s.validateStatement(content); err != nil {
			return nil, err
		}
		out = append(out, content)
	}
	if len(out) == 0 {
		return nil, ErrInvalidInput
	}
	return out, nil
}

func (s *Service) validatePDF(id *uuid.UUID) error {
	if id == nil || *id == uuid.Nil {
		return ErrInvalidInput
	}
	if s.statementPDFValidator != nil {
		return s.statementPDFValidator(*id)
	}
	return nil
}

func (s *Service) validateStatement(c LocalizedContent) error {
	hasStandard := c.InputSpec != "" || c.OutputSpec != "" || len(c.Samples) > 0 || c.Constraints != ""
	switch c.StatementMode {
	case "standard":
		if c.PDFFileID != nil || len(c.Sections) > 0 {
			return ErrInvalidInput
		}
		for _, sample := range c.Samples {
			if sample.Input == nil || sample.Output == nil {
				return ErrInvalidInput
			}
		}
	case "markdown":
		if hasStandard || c.PDFFileID != nil || len(c.Sections) > 0 {
			return ErrInvalidInput
		}
	case "pdf":
		if hasStandard || c.Statement != "" || len(c.Sections) > 0 {
			return ErrInvalidInput
		}
		return s.validatePDF(c.PDFFileID)
	case "custom":
		if hasStandard || c.Statement != "" || c.PDFFileID != nil || len(c.Sections) == 0 {
			return ErrInvalidInput
		}
		for _, section := range c.Sections {
			if utf8.RuneCountInString(section.Title) > 255 {
				return ErrInvalidInput
			}
			switch section.Type {
			case "markdown":
				if section.PDFFileID != nil || section.Sample != nil {
					return ErrInvalidInput
				}
			case "pdf":
				if section.Markdown != "" || section.Sample != nil {
					return ErrInvalidInput
				}
				if err := s.validatePDF(section.PDFFileID); err != nil {
					return err
				}
			case "sample":
				if section.Markdown != "" || section.PDFFileID != nil || section.Sample == nil || section.Sample.Input == nil || section.Sample.Output == nil {
					return ErrInvalidInput
				}
			default:
				return ErrInvalidInput
			}
		}
	default:
		return ErrInvalidInput
	}
	return nil
}

func copyPointer[T any](in *T) *T {
	if in == nil {
		return nil
	}
	value := *in
	return &value
}

func cloneSample(in StatementSample) StatementSample {
	in.Input = copyPointer(in.Input)
	in.Output = copyPointer(in.Output)
	return in
}

func cloneBranches(in []LocalizedContent) []LocalizedContent {
	if in == nil {
		return nil
	}
	out := make([]LocalizedContent, len(in))
	for i, c := range in {
		if c.StatementMode == "" {
			c.StatementMode = "standard"
		}
		c.PDFFileID = copyPointer(c.PDFFileID)
		if c.Samples != nil {
			samples := make([]StatementSample, len(c.Samples))
			for j, sample := range c.Samples {
				samples[j] = cloneSample(sample)
			}
			c.Samples = samples
		}
		if c.Sections != nil {
			sections := append([]StatementSection{}, c.Sections...)
			for j := range sections {
				sections[j].PDFFileID = copyPointer(sections[j].PDFFileID)
				if sections[j].Sample != nil {
					sample := cloneSample(*sections[j].Sample)
					sections[j].Sample = &sample
				}
			}
			c.Sections = sections
		}
		out[i] = c
	}
	return out
}

// CloneContent preserves statement data while giving editors and translators
// independent sample pointers and section slices.
func CloneContent(content LocalizedContent) LocalizedContent {
	return cloneBranches([]LocalizedContent{content})[0]
}

func cloneRevision(in Revision) Revision {
	in.Branches = cloneBranches(in.Branches)
	in.TypeConfig = cloneMap(in.TypeConfig)
	in.PublishedAt = copyPointer(in.PublishedAt)
	in.metadata = cloneMetadata(in.metadata)
	return in
}
