package api

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
)

type submissionRequest struct {
	ProblemSlug   string              `json:"problemSlug"`
	ProblemLabel  string              `json:"problemLabel"`
	TeamID        *uuid.UUID          `json:"teamId"`
	Language      string              `json:"language"`
	Source        string              `json:"source"`
	PartnerSource string              `json:"partnerSource"`
	OpenSource    *bool               `json:"openSource"`
	Public        *bool               `json:"isPublic"`
	Reason        string              `json:"reason"`
	Answers       []judge.AnswerInput `json:"-"`
}

// One multipart request covers all files and one CAPTCHA verification.
func decodeSubmission(w http.ResponseWriter, r *http.Request, input *submissionRequest) error {
	return (&Server{}).decodeSubmissionWithProgress(w, r, uuid.Nil, uuid.Nil, false, input)
}

func (s *Server) decodeSubmissionWithProgress(w http.ResponseWriter, r *http.Request, actorID, uploadID uuid.UUID, progress bool, input *submissionRequest) error {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind != "multipart/form-data" {
		return decode(r, input)
	}
	r.Body = http.MaxBytesReader(w, r.Body, judge.MaxAnswerTotalBytes+(1<<20))
	var progressBody *receivingBody
	if progress && s != nil {
		progressBody = s.trackUploadReceiving(r, actorID, uploadID)
	}
	reader, err := r.MultipartReader()
	if err != nil {
		return err
	}
	metadataSeen := false
	total := 0
	seen := map[string]bool{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			if progressBody != nil {
				progressBody.finish()
			}
			break
		}
		if err != nil {
			return err
		}
		_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if err != nil {
			return err
		}
		if params["name"] == "metadata" && params["filename"] == "" {
			if metadataSeen {
				return judge.ErrInvalidSubmission
			}
			metadataSeen = true
			metadata, err := io.ReadAll(io.LimitReader(part, (16<<10)+1))
			if err != nil || len(metadata) > 16<<10 {
				return judge.ErrInvalidSubmission
			}
			decoder := json.NewDecoder(bytes.NewReader(metadata))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(input); err != nil {
				return err
			}
			if decoder.Decode(new(any)) != io.EOF {
				return judge.ErrInvalidSubmission
			}
			continue
		}
		if params["name"] != "answers" || len(input.Answers) >= judge.MaxAnswerFiles {
			return judge.ErrInvalidSubmission
		}
		name := params["filename"]
		if !problem.ValidSubmissionFileName(name) || seen[name] {
			return judge.ErrInvalidSubmission
		}
		seen[name] = true
		content, err := io.ReadAll(io.LimitReader(part, judge.MaxAnswerFileBytes+1))
		total += len(content)
		if err != nil || len(content) > judge.MaxAnswerFileBytes || total > judge.MaxAnswerTotalBytes {
			return judge.ErrInvalidSubmission
		}
		input.Answers = append(input.Answers, judge.AnswerInput{Name: name, Data: content})
	}
	if !metadataSeen || len(input.Answers) == 0 {
		return judge.ErrInvalidSubmission
	}
	return nil
}
