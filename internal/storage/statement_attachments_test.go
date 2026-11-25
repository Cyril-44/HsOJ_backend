package storage

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func TestStatementAttachmentBindingsAreProblemScoped(t *testing.T) {
	s, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner, first := uuid.New(), uuid.New()
	file, err := s.PutStatementAttachment(context.Background(), owner, "problem-a", "image.png", "image", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if !s.IsStatementAttachment(context.Background(), "problem-a", file.ID) || s.IsStatementAttachment(context.Background(), "problem-b", file.ID) {
		t.Fatal("attachment binding escaped its problem")
	}
	if !s.IsProblemBoundStatementAttachment(context.Background(), file.ID) {
		t.Fatal("bound attachment missing global generic-download guard")
	}
	if err := s.BindStatementAttachment(context.Background(), first, "problem-b", file.ID); err != nil {
		t.Fatal(err)
	}
	if !s.IsStatementAttachment(context.Background(), "problem-b", file.ID) {
		t.Fatal("shared UUID did not retain an independent second binding")
	}
	if _, err := s.PutStatementAttachment(context.Background(), owner, "problem-c", "x", "x", "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := s.BindStatementAttachment(context.Background(), owner, "problem-c", "not-a-uuid"); err != ErrInvalid {
		t.Fatalf("invalid binding accepted: %v", err)
	}
}

func TestStatementAttachmentValidationAndCreateBinding(t *testing.T) {
	s, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner, outsider := uuid.New(), uuid.New()
	file, err := s.Put(context.Background(), Assets, owner, "", "bytes", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.MustParse(file.ID)
	if err := s.ValidateStatementAttachment(context.Background(), owner, "new-problem", id, true); err != nil {
		t.Fatalf("owner asset should be eligible for first-problem binding: %v", err)
	}
	if err := s.ValidateStatementAttachment(context.Background(), outsider, "new-problem", id, true); err == nil {
		t.Fatal("another user's unbound asset passed create validation")
	}
	if err := s.ValidateStatementAttachment(context.Background(), owner, "new-problem", id, false); err == nil {
		t.Fatal("unbound asset passed edit validation")
	}
	problemID := uuid.New()
	if err := s.BindInitialStatementAttachments(context.Background(), nil, owner, problemID, "new-problem", []uuid.UUID{id}); err != nil {
		t.Fatal(err)
	}
	if err := s.ValidateStatementAttachment(context.Background(), outsider, "new-problem", id, false); err != nil {
		t.Fatalf("exact problem binding should grant statement reference irrespective of uploader: %v", err)
	}
	if err := s.ValidateStatementAttachment(context.Background(), owner, "other-problem", id, false); err == nil {
		t.Fatal("attachment binding was accepted for another problem")
	}
}

func TestStatementAttachmentForkBinding(t *testing.T) {
	s, err := New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner, collaborator := uuid.New(), uuid.New()
	boundPDF, err := s.PutStatementAttachment(context.Background(), owner, "source-prob", "statement.pdf", "%PDF-1.4", "application/pdf")
	if err != nil {
		t.Fatal(err)
	}
	unboundAsset, err := s.Put(context.Background(), Assets, owner, "", "secret", "application/pdf")
	if err != nil {
		t.Fatal(err)
	}
	pdfID := uuid.MustParse(boundPDF.ID)
	unboundID := uuid.MustParse(unboundAsset.ID)

	if err := s.BindForkStatementAttachments(context.Background(), nil, collaborator, uuid.New(), "forked-prob", "source-prob", []uuid.UUID{unboundID}); err == nil {
		t.Fatal("fork must reject asset neither owned by actor nor bound to source problem")
	}
	if err := s.BindForkStatementAttachments(context.Background(), nil, collaborator, uuid.New(), "forked-prob", "source-prob", []uuid.UUID{pdfID}); err != nil {
		t.Fatalf("fork should bind source problem attachment for collaborator: %v", err)
	}
	if !s.IsStatementAttachment(context.Background(), "forked-prob", boundPDF.ID) {
		t.Fatal("forked problem missing independent attachment binding")
	}
	if err := s.ValidateStatementAttachment(context.Background(), collaborator, "forked-prob", pdfID, false); err != nil {
		t.Fatalf("collaborator edit validation on forked problem failed: %v", err)
	}
}
