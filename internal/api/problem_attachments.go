package api

import (
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
	teamModel "hsoj/internal/team"
)

var statementAssetReference = regexp.MustCompile(`(?:^|[\s(])(/assets/([0-9a-fA-F-]{36}))(?:$|[\s),])`)

func referencedStatementAttachment(branches []problem.LocalizedContent, fileID uuid.UUID) bool {
	containsReference := func(markdown string) bool {
		for _, match := range statementAssetReference.FindAllStringSubmatch(markdown, -1) {
			if parsed, err := uuid.Parse(match[2]); err == nil && parsed == fileID {
				return true
			}
		}
		return false
	}
	for _, branch := range branches {
		if branch.PDFFileID != nil && *branch.PDFFileID == fileID {
			return true
		}
		if containsReference(branch.Statement) {
			return true
		}
		for _, section := range branch.Sections {
			if section.PDFFileID != nil && *section.PDFFileID == fileID || containsReference(section.Markdown) {
				return true
			}
		}
	}
	return false
}

func (s *Server) statementAttachmentUpload(w http.ResponseWriter, r *http.Request, slug string, actor uuid.UUID) {
	r.Body = http.MaxBytesReader(w, r.Body, 20<<20)
	if err := r.ParseMultipartForm(20 << 20); err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "expected multipart/form-data with one file", nil)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "file part is required", nil)
		return
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, (20<<20)+1))
	if err != nil || len(content) > 20<<20 {
		httpx.Fail(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "attachment exceeds 20 MiB", nil)
		return
	}
	contentType := header.Header.Get("Content-Type")
	if contentType == "" {
		contentType = mime.TypeByExtension(strings.ToLower(pathExt(header.Filename)))
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	} else if mediaType, params, err := mime.ParseMediaType(contentType); err != nil {
		contentType = "application/octet-stream"
	} else if len(params) == 0 {
		contentType = mediaType
	}
	record, err := s.storageService.PutStatementAttachment(r.Context(), actor, slug, header.Filename, string(content), contentType)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	// The UI stores only the UUID. Document markdown must refer to the asset
	// with the stable, same-origin relative form /assets/{uuid}.
	httpx.Write(w, r, http.StatusCreated, map[string]any{"file": record, "fileId": record.ID, "reference": "/assets/" + record.ID})
}

func pathExt(name string) string {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[i:]
	}
	return ""
}

func (s *Server) problemStatementAttachments(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	slug := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slug")))
	if !s.problemService.Can(actor.ID, slug, problem.PermissionEdit) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	if r.Method == http.MethodPost {
		s.statementAttachmentUpload(w, r, slug, actor.ID)
		return
	}
	ids, err := s.storageService.StatementAttachmentFileIDs(r.Context(), slug)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	items := make([]storage.FileRecord, 0, len(ids))
	for _, id := range ids {
		if f, err := s.storageService.Record(id); err == nil {
			items = append(items, f)
		}
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) serveStatementAttachment(w http.ResponseWriter, r *http.Request, slug, fileID string, branches []problem.LocalizedContent) {
	id, err := uuid.Parse(fileID)
	if err != nil || id == uuid.Nil || id.String() != strings.ToLower(fileID) || !referencedStatementAttachment(branches, id) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "attachment not found", nil)
		return
	}
	record, err := s.storageService.StatementAttachment(r.Context(), slug, id.String())
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	content, err := s.storageService.Get(r.Context(), record.ID)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Content-Type", record.ContentType)
	disposition := "attachment"
	if mediaType, _, e := mime.ParseMediaType(record.ContentType); e == nil && (mediaType == "application/pdf" || strings.HasPrefix(mediaType, "image/")) {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"`, disposition, id.String()))
	_, _ = io.WriteString(w, content)
}

func (s *Server) problemStatementAttachmentDownload(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	slug := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slug")))
	detail, err := s.problemService.ReaderProblem(actor.ID, slug)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	published, ok := problem.PublishedDetail(detail)
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "problem not found", nil)
		return
	}
	s.serveStatementAttachment(w, r, slug, chi.URLParam(r, "fileId"), published.CurrentRevision.Branches)
}

func (s *Server) editorStatementAttachmentDownload(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	slug := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slug")))
	if !s.problemService.Can(actor.ID, slug, problem.PermissionEdit) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	snapshot, err := s.problemService.Editor(actor.ID, slug)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	s.serveStatementAttachment(w, r, slug, chi.URLParam(r, "fileId"), snapshot.CurrentRevision.Branches)
}

func (s *Server) contestStatementAttachmentAccess(w http.ResponseWriter, r *http.Request) (uuid.UUID, string, []problem.LocalizedContent, bool) {
	actor, _ := s.auth.ContextUser(r.Context())
	contestID, err := uuid.Parse(chi.URLParam(r, "contestId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid contest id", nil)
		return uuid.Nil, "", nil, false
	}
	contest, ok := s.teamService.Contest(contestID)
	if !ok || !s.teamService.CanViewContest(actor.ID, contest) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest not found", nil)
		return uuid.Nil, "", nil, false
	}
	target, ok := s.teamService.ContestProblemByLabel(contestID, chi.URLParam(r, "problemLabel"))
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "contest problem not found", nil)
		return uuid.Nil, "", nil, false
	}
	access, err := s.teamService.ContestAccess(actor.ID, contestID, time.Now().UTC())
	if err != nil {
		s.writeTeamError(w, r, err)
		return uuid.Nil, "", nil, false
	}
	if !access.ReadProblems {
		if !contest.Running(time.Now().UTC()) {
			s.writeTeamError(w, r, teamModel.ErrContestNotRunning)
		} else {
			s.writeTeamError(w, r, teamModel.ErrNotRegistered)
		}
		return uuid.Nil, "", nil, false
	}
	if s.problemService.ExplicitlyDenied(actor.ID, target.ProblemSlug) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "problem not found", nil)
		return uuid.Nil, "", nil, false
	}
	detail, err := s.problemService.SystemReaderProblem(uuid.Nil, target.ProblemSlug)
	if err != nil {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "problem not found", nil)
		return uuid.Nil, "", nil, false
	}
	return actor.ID, target.ProblemSlug, detail.CurrentRevision.Branches, true
}

func (s *Server) contestProblemStatementAttachments(w http.ResponseWriter, r *http.Request) {
	actorID, slug, _, ok := s.contestStatementAttachmentAccess(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		ids, err := s.storageService.StatementAttachmentFileIDs(r.Context(), slug)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		items := []storage.FileRecord{}
		for _, id := range ids {
			fileID, e := uuid.Parse(id)
			if e == nil {
				detail, de := s.problemService.SystemReaderProblem(uuid.Nil, slug)
				if de == nil && referencedStatementAttachment(detail.CurrentRevision.Branches, fileID) {
					if f, e := s.storageService.Record(id); e == nil {
						items = append(items, f)
					}
				}
			}
		}
		httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
		return
	}
	contestID, _ := uuid.Parse(chi.URLParam(r, "contestId"))
	access, _ := s.teamService.ContestAccess(actorID, contestID, time.Now().UTC())
	if !access.Manage {
		s.writeTeamError(w, r, teamModel.ErrForbidden)
		return
	}
	if !s.problemService.Can(actorID, slug, problem.PermissionEdit) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	s.statementAttachmentUpload(w, r, slug, actorID)
}

func (s *Server) contestProblemStatementAttachmentDownload(w http.ResponseWriter, r *http.Request) {
	_, slug, branches, ok := s.contestStatementAttachmentAccess(w, r)
	if !ok {
		return
	}
	s.serveStatementAttachment(w, r, slug, chi.URLParam(r, "fileId"), branches)
}
