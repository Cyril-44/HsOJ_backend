package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

type temporaryMetadata struct {
	Language      string `json:"language"`
	Source        string `json:"source"`
	TimeLimitMS   int    `json:"timeLimitMs"`
	MemoryLimitKB int    `json:"memoryLimitKb"`
	Checker       string `json:"checker"`
	Cases         []struct {
		Name   string `json:"name"`
		Input  string `json:"input"`
		Answer string `json:"answer"`
	} `json:"cases"`
}

// A complete temporary data set is uploaded in one request and one verification.
// File contents never enter the problem catalog or the judge request payload.
func (s *Server) createTemporarySubmission(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	if !s.domainService.AllowedByDefault(actor.ID, domain.GlobalDomainID, domain.PermSubmissionCreate) {
		httpx.Fail(w, r, 403, "forbidden", "submission permission denied", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, judge.MaxTemporaryBytes+(2<<20))
	reader, err := r.MultipartReader()
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "multipart form required", nil)
		return
	}
	var metadata temporaryMetadata
	seenMetadata := false
	allowed := map[string]bool{}
	files := map[string]uuid.UUID{}
	var total int64
	fail := func() {
		httpx.Fail(w, r, 400, "invalid_input", "provide code and matching input/answer files within the temporary data limits", nil)
	}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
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
		if params["name"] == "metadata" && params["filename"] == "" {
			if seenMetadata {
				fail()
				return
			}
			seenMetadata = true
			raw, err := io.ReadAll(io.LimitReader(part, (1<<20)+(64<<10)+1))
			if err != nil || len(raw) > (1<<20)+(64<<10) {
				fail()
				return
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&metadata) != nil || decoder.Decode(new(any)) != io.EOF || strings.TrimSpace(metadata.Source) == "" || len(metadata.Source) > 1<<20 || !problem.ValidLanguageRef(metadata.Language) || len(metadata.Cases) == 0 || len(metadata.Cases) > judge.MaxTemporaryCases {
				fail()
				return
			}
			if judge.ValidateTemporaryConfiguration(&judge.TemporaryInput{TimeLimitMS: metadata.TimeLimitMS, MemoryLimitKB: metadata.MemoryLimitKB, Checker: metadata.Checker}) != nil {
				fail()
				return
			}
			names := map[string]bool{}
			for _, item := range metadata.Cases {
				if strings.TrimSpace(item.Name) == "" || len(item.Name) > 128 || names[item.Name] || !problem.ValidSubmissionFileName(item.Input) || !problem.ValidSubmissionFileName(item.Answer) {
					fail()
					return
				}
				names[item.Name] = true
				allowed[item.Input] = true
				allowed[item.Answer] = true
			}
			continue
		}
		name := params["filename"]
		if !seenMetadata || params["name"] != "files" || !allowed[name] || files[name] != uuid.Nil {
			fail()
			return
		}
		content, err := io.ReadAll(io.LimitReader(part, (64<<20)+1))
		total += int64(len(content))
		if err != nil || len(content) > 64<<20 || total > judge.MaxTemporaryBytes {
			fail()
			return
		}
		record, err := s.storageService.PutNamed(r.Context(), storage.UserData, actor.ID, "", name, string(content), "application/octet-stream")
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
		files[name], err = uuid.Parse(record.ID)
		if err != nil {
			s.writeStorageError(w, r, err)
			return
		}
	}
	if !seenMetadata || len(files) != len(allowed) {
		fail()
		return
	}
	temporary := &judge.TemporaryInput{TimeLimitMS: metadata.TimeLimitMS, MemoryLimitKB: metadata.MemoryLimitKB, Checker: metadata.Checker}
	for _, item := range metadata.Cases {
		temporary.Cases = append(temporary.Cases, judge.TemporaryCaseInput{Name: item.Name, InputFileID: files[item.Input], AnswerFileID: files[item.Answer]})
	}
	var publisher judge.JobPublisher
	if s.redis != nil {
		publisher = func(ctx context.Context, job judge.Job) error {
			_, err := judge.PublishJob(ctx, s.redis, s.cfg.JudgeJobsStream, job)
			return err
		}
	}
	view, err := s.judgeService.Create(r.Context(), judge.SubmissionInput{Actor: actor.ID, Language: metadata.Language, SourceText: metadata.Source, Temporary: temporary, Reason: "temporary submission", IdempotencyKey: r.Header.Get("Idempotency-Key")}, publisher)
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
