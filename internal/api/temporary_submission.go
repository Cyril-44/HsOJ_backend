package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
	teamModel "hsoj/internal/team"
)

type temporaryMetadata struct {
	Language string `json:"language"`
	judge.TemporaryInput
}
type temporaryUploadedFile struct {
	Name      string `json:"name"`
	FileID    string `json:"fileId"`
	Size      int64  `json:"size"`
	Preview   string `json:"preview"`
	Truncated bool   `json:"truncated"`
}

func (s *Server) temporaryAllowed(w http.ResponseWriter, r *http.Request) bool {
	actor, _ := s.auth.ContextUser(r.Context())
	if !s.teamService.AllowedByDefault(actor.ID, uuid.Nil, teamModel.PermSubmissionCreate) {
		httpx.Fail(w, r, 403, "forbidden", "submission permission denied", nil)
		return false
	}
	return true
}

// One verification covers a whole private upload batch, including link imports
// and bounded ZIP expansion. Metadata and file bytes never enter a problem.
func (s *Server) uploadTemporaryFiles(w http.ResponseWriter, r *http.Request) {
	if !s.temporaryAllowed(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	fail := func() {
		httpx.Fail(w, r, 400, "invalid_input", "use plain filenames; each file <=64 MiB, total <=128 MiB, at most 1064 files", nil)
	}
	type upload struct{ name, content string }
	uploads := []upload{}
	names := map[string]bool{}
	var total int64
	add := func(name, content string) bool {
		if !problem.ValidSubmissionFileName(name) || names[name] || len(content) > 64<<20 || len(uploads) >= judge.MaxTemporaryFiles {
			return false
		}
		total += int64(len(content))
		if total > judge.MaxTemporaryBytes {
			return false
		}
		names[name] = true
		uploads = append(uploads, upload{name, content})
		return true
	}
	expand := func(name, content string) bool {
		if !strings.HasSuffix(strings.ToLower(name), ".zip") {
			return add(name, content)
		}
		archive, err := zip.NewReader(strings.NewReader(content), int64(len(content)))
		if err != nil || len(archive.File) > judge.MaxTemporaryFiles {
			return false
		}
		for _, entry := range archive.File {
			// Only regular plain filenames are accepted; no directories, links or paths.
			if !entry.Mode().IsRegular() || !problem.ValidSubmissionFileName(entry.Name) || entry.UncompressedSize64 > 64<<20 || entry.UncompressedSize64 > uint64(judge.MaxTemporaryBytes-total) {
				return false
			}
			part, err := entry.Open()
			if err != nil {
				return false
			}
			raw, readErr := io.ReadAll(io.LimitReader(part, (64<<20)+1))
			closeErr := part.Close()
			if readErr != nil || closeErr != nil || !add(entry.Name, string(raw)) {
				return false
			}
		}
		return true
	}
	importLinks := func(links []struct {
		URL  string `json:"url"`
		Name string `json:"name,omitempty"`
	}) bool {
		for index, link := range links {
			fetched, err := s.fetchImportObserved(r.Context(), link.URL, link.Name, s.importDownloadObserver(r, actor.ID, uploadID, progress, index+1, len(links)))
			if err != nil {
				var imp *importError
				if errors.As(err, &imp) {
					httpx.Fail(w, r, imp.status, imp.code, imp.message, imp.details)
				} else {
					httpx.Fail(w, r, 502, "import_failed", "file import failed", nil)
				}
				return false
			}
			if !expand(fetched.Name, fetched.Content) {
				fail()
				return false
			}
		}
		return true
	}

	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind == "application/json" {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		var input struct {
			URL  string `json:"url"`
			Name string `json:"name,omitempty"`
			URLs []struct {
				URL  string `json:"url"`
				Name string `json:"name,omitempty"`
			} `json:"urls"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
			fail()
			return
		}
		hasSingle := strings.TrimSpace(input.URL) != ""
		hasMany := len(input.URLs) > 0
		if (hasSingle && hasMany) || (!hasSingle && !hasMany) || len(input.URLs) > 32 {
			fail()
			return
		}
		links := input.URLs
		if hasSingle {
			links = []struct {
				URL  string `json:"url"`
				Name string `json:"name,omitempty"`
			}{{URL: input.URL, Name: input.Name}}
		}
		if !importLinks(links) {
			return
		}
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, judge.MaxTemporaryBytes+(2<<20))
		var progressBody *receivingBody
		if progress {
			progressBody = s.trackUploadReceiving(r, actor.ID, uploadID)
		}
		reader, err := r.MultipartReader()
		if err != nil {
			fail()
			return
		}
		seenURLs := false
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				if progressBody != nil {
					progressBody.finish()
				}
				break
			}
			if err != nil {
				fail()
				return
			}
			_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
			if err != nil {
				fail()
				return
			}
			if params["name"] == "urls" && params["filename"] == "" {
				if seenURLs {
					fail()
					return
				}
				seenURLs = true
				raw, err := io.ReadAll(io.LimitReader(part, (64<<10)+1))
				if err != nil || len(raw) > 64<<10 {
					fail()
					return
				}
				var urls []struct {
					URL  string `json:"url"`
					Name string `json:"name,omitempty"`
				}
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.DisallowUnknownFields()
				if decoder.Decode(&urls) != nil || decoder.Decode(new(any)) != io.EOF || len(urls) > 32 {
					fail()
					return
				}
				if !importLinks(urls) {
					return
				}
				continue
			}
			if params["name"] != "files" || !problem.ValidSubmissionFileName(params["filename"]) {
				fail()
				return
			}
			// ZIP compression is bounded separately from its expanded content.
			raw, err := io.ReadAll(io.LimitReader(part, judge.MaxTemporaryBytes+1))
			if err != nil || int64(len(raw)) > judge.MaxTemporaryBytes || !expand(params["filename"], string(raw)) {
				fail()
				return
			}
		}
	}
	if len(uploads) == 0 {
		fail()
		return
	}
	files := make([]temporaryUploadedFile, 0, len(uploads))
	var saved int64
	for index, item := range uploads {
		s.publishUploadPhase(r, actor.ID, uploadID, progress, "saving", index+1, len(uploads), saved, total)
		record, err := s.storageService.PutNamed(r.Context(), storage.UserData, actor.ID, "", item.name, item.content, "application/octet-stream")
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		saved += int64(len(item.content))
		// UTF-8 replacement can expand binary bytes; truncate the resulting text too.
		preview := strings.ToValidUTF8(item.content[:min(len(item.content), 1024)], "�")
		if len(preview) > 1024 {
			end := 1024
			for end > 0 && !utf8.RuneStart(preview[end]) {
				end--
			}
			preview = preview[:end]
		}
		files = append(files, temporaryUploadedFile{Name: item.name, FileID: record.ID, Size: int64(len(item.content)), Preview: preview, Truncated: len(item.content) > 1024})
	}
	s.publishUploadPhase(r, actor.ID, uploadID, progress, "committing", len(uploads), len(uploads), total, total)
	httpx.Write(w, r, 201, map[string]any{"items": files})
}

func (s *Server) createTemporarySubmission(w http.ResponseWriter, r *http.Request) {
	if !s.temporaryAllowed(w, r) {
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	// One MiB of source may expand to six MiB after JSON escaping.
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	var metadata temporaryMetadata
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&metadata) != nil || decoder.Decode(new(any)) != io.EOF || !problem.ValidLanguageRef(metadata.Language) {
		httpx.Fail(w, r, 400, "invalid_input", "provide source text or one uploaded source file, matching test files and valid execution limits", nil)
		return
	}
	var publisher judge.JobPublisher
	if s.redis != nil {
		publisher = func(ctx context.Context, job judge.Job) error {
			_, err := judge.PublishJob(ctx, s.redis, s.cfg.JudgeJobsStream, job)
			return err
		}
	}
	view, err := s.judgeService.Create(r.Context(), judge.SubmissionInput{Actor: actor.ID, Language: metadata.Language, Temporary: &metadata.TemporaryInput, Reason: "temporary submission", IdempotencyKey: r.Header.Get("Idempotency-Key")}, publisher)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, view)
}

func (a objectStoreAdapter) PinnedRecord(id string) (judge.StoredObject, bool) {
	record, err := a.service.PinnedRecord(context.Background(), id)
	if err != nil {
		return judge.StoredObject{}, false
	}
	return judge.StoredObject{OwnerID: record.OwnerID, ID: record.ID, ObjectKey: record.ObjectKey, SHA256: record.Checksum, Bytes: record.Size, Category: string(record.Category), ProblemSlug: record.ProblemSlug}, true
}
